package riung

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultCacheTTL = 60 * time.Second
	// staleFor is how long an answer may still be served while Riung answers
	// 429 or 503. It matches the lifetime of the signed image links in posts,
	// so a stale answer never carries links that expired long ago.
	staleFor = time.Hour
	// maxCacheEntries caps the cache. Keys are a fixed route set times the page
	// parameters, plus item IDs.
	maxCacheEntries = 1000

	defaultLimit = 20
	maxLimit     = 100
	maxOffset    = 100000
)

// HandlerOption configures the proxy handler.
type HandlerOption func(*handler)

// PublicRead serves without a user check. It is the only way to do so: pass a
// nil authorize function together with this option. In this mode the member
// list is never served (404).
func PublicRead() HandlerOption {
	return func(h *handler) { h.public = true }
}

// WithCacheTTL sets how long an answer is kept (default 60 s). Zero or less
// disables the cache, including the stale answer served on 429 and 503.
func WithCacheTTL(ttl time.Duration) HandlerOption {
	return func(h *handler) { h.ttl = ttl }
}

// WithMembership serves GET /membership: whether the signed-in user is a
// member of the space. emailOf must return the email of the user who makes
// the request, taken from your own session and verified by you, never from
// anything the app sends: otherwise one user could look up another person.
// Return an empty email for a user without a verified email (answered as not
// a member, without asking Riung) and an error for a request without a valid
// session (answered 401).
//
// The API key needs the members:lookup scope. This option cannot be combined
// with PublicRead, which has no user.
func WithMembership(emailOf func(*http.Request) (string, error)) HandlerOption {
	return func(h *handler) { h.emailOf = emailOf }
}

type handler struct {
	client    *Client
	authorize func(*http.Request) error
	emailOf   func(*http.Request) (string, error)
	public    bool
	ttl       time.Duration

	// Per-process cache: each instance of the partner's server keeps its own.
	// Move it to a shared store if instances must agree or the Riung quota is
	// spent across many instances.
	mu    sync.Mutex
	cache map[string]cacheEntry
}

type cacheEntry struct {
	body []byte
	at   time.Time
}

// NewHandler returns the proxy the partner's own apps call instead of Riung.
// Mount it under a prefix with http.StripPrefix:
//
//	mux.Handle("/riung/", http.StripPrefix("/riung", riung.NewHandler(client, authorize)))
//
// authorize is called for every request and must return an error unless the
// request comes from a signed-in user of the partner's app. NewHandler panics
// when authorize is nil, unless PublicRead is given; it also panics when both
// are given, because the intent is then unclear.
func NewHandler(client *Client, authorize func(*http.Request) error, options ...HandlerOption) http.Handler {
	h := &handler{client: client, authorize: authorize, ttl: defaultCacheTTL, cache: map[string]cacheEntry{}}
	for _, option := range options {
		option(h)
	}
	switch {
	case client == nil:
		panic("riung: NewHandler needs a client")
	case authorize == nil && !h.public:
		panic("riung: NewHandler needs an authorize function; pass riung.PublicRead() to serve without a user check")
	case authorize != nil && h.public:
		panic("riung: pass either an authorize function or riung.PublicRead(), not both")
	case h.emailOf != nil && h.public:
		panic("riung: WithMembership needs a signed-in user and cannot be combined with riung.PublicRead()")
	}
	return h
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	header := w.Header()
	header.Set("Content-Type", "application/json")
	header.Set("X-Content-Type-Options", "nosniff")
	if !h.public {
		header.Set("Cache-Control", "no-store")
	}

	if r.Method != http.MethodGet {
		header.Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "only GET is supported")
		return
	}
	if !h.public && h.authorize(r) != nil {
		writeError(w, http.StatusUnauthorized, "UNAUTHENTICATED", "sign in to continue")
		return
	}

	// Nothing of the incoming request goes upstream except what is parsed here:
	// a fixed route, a UUID, and a validated limit and offset.
	path := r.URL.Path
	switch {
	case path == "/membership" && h.emailOf != nil:
		h.serveMembership(w, r)
	case path == "/space":
		h.serve(w, r, path, nil)
	case path == "/members" && !h.public, path == "/events", path == "/announcements", path == "/posts":
		page, ok := pageParams(r)
		if !ok {
			writeError(w, http.StatusUnprocessableEntity, "VALIDATION_ERROR",
				"limit must be 1 to 100 and offset 0 to 100000")
			return
		}
		h.serve(w, r, path, &page)
	case isItemPath(path, "/events/"), isItemPath(path, "/announcements/"), isItemPath(path, "/posts/"):
		h.serve(w, r, strings.ToLower(path), nil)
	default:
		writeError(w, http.StatusNotFound, "NOT_FOUND", "not found")
	}
}

func isItemPath(path, prefix string) bool {
	return strings.HasPrefix(path, prefix) && isUUID(path[len(prefix):])
}

// pageParams reads limit and offset, applying the API defaults.
func pageParams(r *http.Request) (PageParams, bool) {
	query := r.URL.Query()
	page := PageParams{Limit: defaultLimit}
	if values, present := query["limit"]; present {
		limit, err := strconv.Atoi(values[0])
		if err != nil || limit < 1 || limit > maxLimit {
			return page, false
		}
		page.Limit = limit
	}
	if values, present := query["offset"]; present {
		offset, err := strconv.Atoi(values[0])
		if err != nil || offset < 0 || offset > maxOffset {
			return page, false
		}
		page.Offset = offset
	}
	return page, true
}

func (h *handler) serve(w http.ResponseWriter, r *http.Request, path string, page *PageParams) {
	key := path
	var query url.Values
	if page != nil {
		key += "?limit=" + strconv.Itoa(page.Limit) + "&offset=" + strconv.Itoa(page.Offset)
		query = page.query()
	}

	h.respond(w, key, path, func() (json.RawMessage, error) {
		return h.client.get(r.Context(), path, query)
	})
}

const notMember = `{"member":false,"membership":null}`

// serveMembership answers for the email the partner's own session gives,
// never for one named by the app. The email is sent to Riung in a request
// body and is kept out of URLs, log lines and cache keys.
func (h *handler) serveMembership(w http.ResponseWriter, r *http.Request) {
	email, err := h.emailOf(r)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "UNAUTHENTICATED", "sign in to continue")
		return
	}
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		w.Write([]byte(notMember))
		return
	}
	// ponytail: one upstream lookup per user per TTL, and Riung allows 30 a
	// minute; share the cache across instances or raise the TTL if more than
	// that many distinct users open the app in a minute.
	sum := sha256.Sum256([]byte(email))
	h.respond(w, "/membership#"+string(sum[:]), "/membership", func() (json.RawMessage, error) {
		return h.client.lookupMember(r.Context(), email)
	})
}

// respond serves key from the cache, or from fetch, and maps a failure to the
// proxy errors. logPath names the route in log lines.
func (h *handler) respond(w http.ResponseWriter, key, logPath string, fetch func() (json.RawMessage, error)) {
	cached, found := h.cached(key)
	if found && time.Since(cached.at) < h.ttl {
		w.Write(cached.body)
		return
	}

	body, err := fetch()
	if err == nil {
		h.store(key, body)
		w.Write(body)
		return
	}

	var apiError *Error
	errors.As(err, &apiError)
	switch {
	case errors.Is(err, ErrNotFound):
		writeError(w, http.StatusNotFound, "NOT_FOUND", "not found")
	case errors.Is(err, ErrRateLimited), errors.Is(err, ErrUnavailable):
		if found && time.Since(cached.at) < staleFor {
			w.Write(cached.body)
			return
		}
		wait := int(apiError.RetryAfter.Seconds())
		if wait < 1 {
			wait = 60 // the Riung quota resets every minute
		}
		w.Header().Set("Retry-After", strconv.Itoa(wait))
		writeError(w, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "try again later")
	case errors.Is(err, ErrUnauthenticated), errors.Is(err, ErrInsufficientScope):
		// A server configuration fault: the key is wrong, revoked or lacks a scope.
		log.Printf("riung: the API key was rejected on %s: check RIUNG_API_KEY and its scopes: %v", logPath, err)
		writeError(w, http.StatusBadGateway, "UPSTREAM_REJECTED", "the server could not read from Riung")
	default:
		log.Printf("riung: request for %s failed: %v", logPath, err)
		writeError(w, http.StatusBadGateway, "UPSTREAM_ERROR", "the server could not read from Riung")
	}
}

func (h *handler) cached(key string) (cacheEntry, bool) {
	if h.ttl <= 0 {
		return cacheEntry{}, false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	entry, found := h.cache[key]
	return entry, found
}

func (h *handler) store(key string, body []byte) {
	if h.ttl <= 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, found := h.cache[key]; !found && len(h.cache) >= maxCacheEntries {
		// ponytail: a full cache is emptied in one go; switch to an LRU if
		// callers really page through more than maxCacheEntries distinct pages.
		clear(h.cache)
	}
	h.cache[key] = cacheEntry{body: body, at: time.Now()}
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	type detail struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	body, _ := json.Marshal(struct {
		Error detail `json:"error"`
	}{detail{code, message}})
	w.WriteHeader(status)
	w.Write(body)
}
