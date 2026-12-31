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
	"unicode/utf8"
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
	// maxQuery bounds the search text of /members, in characters.
	maxQuery = 100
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

// WithMemberActions lets the signed-in user act as a member of the space:
// read replies with their own reactions marked, post, reply, react and join.
// It serves POST /posts, POST /posts/{id}/replies, PUT /posts/{id}/reaction
// and POST /join, and marks `reacted` in GET /posts for that user.
//
// It needs WithMembership: every action is done for the email that emailOf
// returns for the request, so the same rule holds and matters more: take the
// email from your own session, never from the app, and only an email you
// verified. What a user does here appears in Riung under that person's name.
//
// The API key needs posts:write, and members:join for POST /join. These
// routes change data: if your sessions are cookies, protect them against
// cross-site requests. The proxy only accepts a JSON body, which a plain HTML
// form cannot send. Riung allows 60 writes per key per minute; limit each
// user on your side.
func WithMemberActions() HandlerOption {
	return func(h *handler) { h.actions = true }
}

type handler struct {
	client    *Client
	authorize func(*http.Request) error
	emailOf   func(*http.Request) (string, error)
	public    bool
	actions   bool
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
	case h.actions && h.emailOf == nil:
		panic("riung: WithMemberActions needs riung.WithMembership to know who acts")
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

	write := h.actions && isWrite(r.Method, r.URL.Path)
	if r.Method != http.MethodGet && !write {
		header.Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "method not allowed")
		return
	}
	if !h.public && h.authorize(r) != nil {
		writeError(w, http.StatusUnauthorized, "UNAUTHENTICATED", "sign in to continue")
		return
	}
	if write {
		h.serveWrite(w, r)
		return
	}

	// Nothing of the incoming request goes upstream except what is parsed here:
	// a fixed route, a UUID, a validated limit and offset, and the bounded
	// search text of /members.
	path := r.URL.Path
	switch {
	case path == "/membership" && h.emailOf != nil:
		h.serveMembership(w, r)
	case path == "/space":
		h.serve(w, r, path, nil)
	case h.actions && (path == "/posts" || isItemPath(path, "/posts/")):
		h.servePostsFor(w, r)
	case path == "/members" && !h.public, path == "/events", path == "/announcements", path == "/posts", isRepliesPath(path):
		page, ok := pageParams(r)
		if !ok {
			writeError(w, http.StatusUnprocessableEntity, "VALIDATION_ERROR",
				"limit must be 1 to 100 and offset 0 to 100000")
			return
		}
		if path == "/members" {
			// The one free text that goes upstream: trimmed and bounded here,
			// sent as a query value and matched literally by Riung.
			page.Query = strings.TrimSpace(r.URL.Query().Get("q"))
			if utf8.RuneCountInString(page.Query) > maxQuery {
				writeError(w, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "q must be at most 100 characters")
				return
			}
		}
		h.serve(w, r, strings.ToLower(path), &page)
	case isItemPath(path, "/events/"), isItemPath(path, "/announcements/"), isItemPath(path, "/posts/"):
		h.serve(w, r, strings.ToLower(path), nil)
	default:
		writeError(w, http.StatusNotFound, "NOT_FOUND", "not found")
	}
}

func isItemPath(path, prefix string) bool {
	return strings.HasPrefix(path, prefix) && isUUID(path[len(prefix):])
}

// isRepliesPath: /posts/{uuid}/replies.
func isRepliesPath(path string) bool {
	id, found := strings.CutSuffix(path, "/replies")
	return found && isItemPath(id, "/posts/")
}

// isWrite reports whether the request is one of the member actions.
func isWrite(method, path string) bool {
	switch method {
	case http.MethodPost:
		return path == "/posts" || path == "/join" || isRepliesPath(path)
	case http.MethodPut:
		id, found := strings.CutSuffix(path, "/reaction")
		return found && isItemPath(id, "/posts/")
	}
	return false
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
		if page.Query != "" {
			// Case is ignored upstream, so one entry serves every casing.
			key += "&q=" + url.QueryEscape(strings.ToLower(page.Query))
		}
		query = page.query()
	}

	h.respond(w, key, path, func() (json.RawMessage, error) {
		return h.client.get(r.Context(), path, query)
	})
}

// userEmail is the email of the user behind the request, from the partner's
// own session. ok is false once the answer (401) has been written.
func (h *handler) userEmail(w http.ResponseWriter, r *http.Request) (email string, ok bool) {
	email, err := h.emailOf(r)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "UNAUTHENTICATED", "sign in to continue")
		return "", false
	}
	return strings.ToLower(strings.TrimSpace(email)), true
}

// servePostsFor serves the feed, or one post, with the reactions of the
// signed-in user marked. The answer is cached per user.
func (h *handler) servePostsFor(w http.ResponseWriter, r *http.Request) {
	email, ok := h.userEmail(w, r)
	if !ok {
		return
	}
	path := strings.ToLower(r.URL.Path)
	var query url.Values
	key := path
	if path == "/posts" {
		page, valid := pageParams(r)
		if !valid {
			writeError(w, http.StatusUnprocessableEntity, "VALIDATION_ERROR",
				"limit must be 1 to 100 and offset 0 to 100000")
			return
		}
		key += "?limit=" + strconv.Itoa(page.Limit) + "&offset=" + strconv.Itoa(page.Offset)
		query = page.query()
	}
	sum := sha256.Sum256([]byte(email))
	h.respond(w, key+"#"+string(sum[:]), path, func() (json.RawMessage, error) {
		return h.client.do(r.Context(), http.MethodGet, path, query, nil, email)
	})
}

// maxWriteBody fits the longest post (5000 characters) in any script.
const maxWriteBody = 32 << 10

// serveWrite does one member action for the signed-in user. Of the incoming
// request only the text, the reaction state and the request ID go upstream;
// the email comes from the partner's session.
func (h *handler) serveWrite(w http.ResponseWriter, r *http.Request) {
	email, ok := h.userEmail(w, r)
	if !ok {
		return
	}
	if mediaType, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";"); strings.TrimSpace(mediaType) != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, "UNSUPPORTED_MEDIA_TYPE", "send a JSON body")
		return
	}
	var input struct {
		Body      *string `json:"body"`
		Reacted   *bool   `json:"reacted"`
		RequestID string  `json:"request_id"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxWriteBody))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || (input.RequestID != "" && !isUUID(input.RequestID)) {
		writeError(w, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "invalid body")
		return
	}
	if email == "" {
		// A user without a verified email is nobody on Riung.
		writeError(w, http.StatusForbidden, "NOT_A_MEMBER", "join the space first")
		return
	}

	path := strings.ToLower(r.URL.Path)
	body := writeBody{Email: email, RequestID: input.RequestID}
	upstream := path
	switch {
	case path == "/join":
		upstream, body.RequestID = "/members/join", ""
	case strings.HasSuffix(path, "/reaction"):
		if input.Reacted == nil {
			writeError(w, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "reacted is required")
			return
		}
		body.Reacted, body.RequestID = input.Reacted, ""
	default:
		if input.Body == nil {
			writeError(w, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "body is required")
			return
		}
		body.Body = input.Body
	}
	result, err := h.client.write(r.Context(), r.Method, upstream, body)
	if err != nil {
		h.writeFailure(w, path, err)
		return
	}
	// ponytail: any change empties the whole cache, so every user reads the
	// new state at once; drop only the entries of that post if writes become
	// frequent enough to hurt the Riung quota.
	h.mu.Lock()
	clear(h.cache)
	h.mu.Unlock()
	w.Write(result)
}

// writeFailure maps a refused member action. Answers about the person or the
// text pass through with their code; the rest are faults of the server.
func (h *handler) writeFailure(w http.ResponseWriter, logPath string, err error) {
	var apiError *Error
	if !errors.As(err, &apiError) {
		log.Printf("riung: request for %s failed: %v", logPath, err)
		writeError(w, http.StatusBadGateway, "UPSTREAM_ERROR", "the server could not reach Riung")
		return
	}
	switch {
	case errors.Is(err, ErrNotMember):
		writeError(w, http.StatusForbidden, "NOT_A_MEMBER", "join the space first")
	case errors.Is(err, ErrForbidden):
		writeError(w, http.StatusForbidden, "FORBIDDEN", "the space does not allow this")
	case errors.Is(err, ErrNoAccount):
		writeError(w, http.StatusNotFound, "ACCOUNT_NOT_FOUND", "create a Riung account with this email first")
	case errors.Is(err, ErrNotFound):
		writeError(w, http.StatusNotFound, "NOT_FOUND", "not found")
	case errors.Is(err, ErrJoinNotOpen):
		writeError(w, http.StatusConflict, "JOIN_NOT_OPEN", "the space is not open to join")
	case errors.Is(err, ErrContentRejected):
		writeError(w, http.StatusUnprocessableEntity, "CONTENT_REJECTED", "the text was refused")
	case errors.Is(err, ErrInvalid):
		writeError(w, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "invalid body")
	case errors.Is(err, ErrRateLimited), errors.Is(err, ErrUnavailable):
		wait := int(apiError.RetryAfter.Seconds())
		if wait < 1 {
			wait = 60
		}
		w.Header().Set("Retry-After", strconv.Itoa(wait))
		writeError(w, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "try again later")
	case errors.Is(err, ErrUnauthenticated), errors.Is(err, ErrInsufficientScope):
		log.Printf("riung: the API key was rejected on %s: check RIUNG_API_KEY and its scopes (posts:write, members:join): %v", logPath, err)
		writeError(w, http.StatusBadGateway, "UPSTREAM_REJECTED", "the server could not write to Riung")
	default:
		log.Printf("riung: request for %s failed: %v", logPath, err)
		writeError(w, http.StatusBadGateway, "UPSTREAM_ERROR", "the server could not write to Riung")
	}
}

const notMember = `{"member":false,"membership":null}`

// serveMembership answers for the email the partner's own session gives,
// never for one named by the app. The email is sent to Riung in a request
// body and is kept out of URLs, log lines and cache keys.
func (h *handler) serveMembership(w http.ResponseWriter, r *http.Request) {
	email, ok := h.userEmail(w, r)
	if !ok {
		return
	}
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
