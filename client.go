// Package riung is the server-side client of the Riung Open API, plus a proxy
// handler that lets a partner's own apps read Riung data, and act as a member,
// through the partner's backend. The API key stays on the server: it is sent to Riung in the
// Authorization header only and never appears in a URL, a log line, an error
// or a response.
package riung

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultBaseURL = "https://api.lokio.link"
	keyPrefix      = "riung_live_"
	// maxBody bounds one upstream answer held in memory.
	maxBody = 16 << 20
)

// Client calls the Riung Open API. It is safe for concurrent use.
type Client struct {
	key     string
	baseURL string
	http    *http.Client

	mu      sync.Mutex
	rate    RateLimit
	hasRate bool
}

// Option configures a Client.
type Option func(*Client)

// WithBaseURL replaces the default https://api.lokio.link. The URL must use
// HTTPS; plain HTTP is accepted for a loopback host only (local development).
func WithBaseURL(baseURL string) Option {
	return func(c *Client) { c.baseURL = baseURL }
}

// WithHTTPClient replaces the default HTTP client (10 s timeout, redirects not
// followed).
func WithHTTPClient(httpClient *http.Client) Option {
	return func(c *Client) { c.http = httpClient }
}

// NewClient returns a client for one API key. Read the key from the
// environment of your server; never ship it in an app.
func NewClient(apiKey string, options ...Option) (*Client, error) {
	if apiKey == "" {
		return nil, errors.New("riung: API key is empty")
	}
	if !strings.HasPrefix(apiKey, keyPrefix) {
		return nil, errors.New("riung: API key must start with " + keyPrefix)
	}
	c := &Client{key: apiKey, baseURL: defaultBaseURL}
	for _, option := range options {
		option(c)
	}
	if c.http == nil {
		c.http = &http.Client{
			Timeout: 10 * time.Second,
			// The API never redirects; following one could send the key elsewhere.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	base, err := url.Parse(c.baseURL)
	if err != nil || base.Host == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" {
		return nil, errors.New("riung: base URL must look like https://host")
	}
	if base.Scheme != "https" && !(base.Scheme == "http" && isLoopback(base.Hostname())) {
		return nil, errors.New("riung: base URL must use HTTPS (plain HTTP is allowed for a loopback host only)")
	}
	c.baseURL = strings.TrimRight(base.String(), "/")
	return c, nil
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// String hides the API key when a client is printed.
func (c *Client) String() string { return "riung.Client(" + c.baseURL + ")" }

// GoString hides the API key when a client is printed with %#v.
func (c *Client) GoString() string { return c.String() }

// PageParams selects one page of a list. A zero Limit means the API default
// (20); the maximum is 100.
type PageParams struct {
	Limit  int
	Offset int
	// Query keeps the items that contain this text. Members only: there it
	// is matched against the member's name, case ignored. At most 100
	// characters.
	Query string
}

// Page is one page of a list. Total counts every item the key may read.
type Page[T any] struct {
	Items  []T   `json:"items"`
	Total  int64 `json:"total"`
	Limit  int   `json:"limit"`
	Offset int   `json:"offset"`
}

// Space is the space the key belongs to.
type Space struct {
	ID                 string  `json:"id"`
	Slug               string  `json:"slug"`
	Name               string  `json:"name"`
	Summary            *string `json:"summary"`
	Description        *string `json:"description"`
	LogoURL            *string `json:"logo_url"`
	CoverImageURL      *string `json:"cover_image_url"`
	Type               string  `json:"type"`
	VerificationStatus string  `json:"verification_status"`
	City               *string `json:"city"`
	Region             *string `json:"region"`
	CountryCode        *string `json:"country_code"`
	Timezone           string  `json:"timezone"`
	// FeedOpen reports whether the feed of the space is on and open to the
	// public. When false, Posts answers an empty page.
	FeedOpen bool `json:"feed_open"`
	// URL opens the space in Riung: the app when installed, the web page
	// otherwise. Nil when the space has no public page; use it as given.
	URL *string `json:"url"`
}

// Member is an active member shown in the space directory. ID is the
// membership ID, stable per member and space.
type Member struct {
	ID       string     `json:"id"`
	Name     string     `json:"name"`
	Roles    []string   `json:"roles"`
	JoinedAt *time.Time `json:"joined_at"`
}

// Event is one scheduled occurrence of a space activity. SeriesID is shared by
// the occurrences of a recurring activity.
type Event struct {
	ID            string    `json:"id"`
	SeriesID      string    `json:"series_id"`
	Title         string    `json:"title"`
	Summary       *string   `json:"summary"`
	Description   *string   `json:"description"`
	Type          string    `json:"type"`
	Visibility    string    `json:"visibility"`
	Timezone      string    `json:"timezone"`
	LocationType  string    `json:"location_type"`
	CoverImageURL *string   `json:"cover_image_url"`
	StartsAt      time.Time `json:"starts_at"`
	EndsAt        time.Time `json:"ends_at"`
	Canceled      bool      `json:"canceled"`
	// URL opens the event in Riung; nil when the space has no public page.
	URL *string `json:"url"`
}

// Announcement is a general announcement published to all members.
type Announcement struct {
	ID          string     `json:"id"`
	Title       string     `json:"title"`
	Body        string     `json:"body"`
	Pinned      bool       `json:"pinned"`
	PublishedAt *time.Time `json:"published_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
	// URL opens the space of the announcement in Riung; an announcement has
	// no page of its own. Nil when the space has no public page.
	URL *string `json:"url"`
}

// Post is a public post of the space feed. Replies are counted, not sent.
type Post struct {
	ID            string      `json:"id"`
	Body          string      `json:"body"` // plain text
	AuthorName    string      `json:"author_name"`
	Category      *string     `json:"category"`
	Pinned        bool        `json:"pinned"`
	PublishedAt   time.Time   `json:"published_at"`
	Images        []PostImage `json:"images"`
	ReactionCount int         `json:"reaction_count"`
	ReplyCount    int         `json:"reply_count"`
	// Reacted is about the member a read was made for (PostsFor, PostFor);
	// false otherwise.
	Reacted bool `json:"reacted"`
	// URL opens the space of the post in Riung; a post has no page of its
	// own. Nil when the space has no public page.
	URL *string `json:"url"`
}

// PostImage is one image of a post. URL is signed and stops working about an
// hour after the answer; do not store it.
type PostImage struct {
	URL string `json:"url"`
}

// Space returns the space the key belongs to. Scope: space:read.
func (c *Client) Space(ctx context.Context) (Space, error) {
	return decode[Space](c.get(ctx, "/space", nil))
}

// Members lists active members shown in the space directory, oldest
// membership first. With page.Query, only members whose name contains that
// text. Scope: members:read.
func (c *Client) Members(ctx context.Context, page PageParams) (Page[Member], error) {
	return decode[Page[Member]](c.get(ctx, "/members", page.query()))
}

// Events lists space activities, one item per scheduled occurrence, newest
// first. Scope: events:read.
func (c *Client) Events(ctx context.Context, page PageParams) (Page[Event], error) {
	return decode[Page[Event]](c.get(ctx, "/events", page.query()))
}

// Event returns one scheduled occurrence. Scope: events:read.
func (c *Client) Event(ctx context.Context, id string) (Event, error) {
	return decode[Event](c.getByID(ctx, "/events/", id))
}

// Posts lists the public posts of the space feed, pinned first, then newest.
// The page is empty when the feed is closed (see Space.FeedOpen).
// Scope: posts:read.
func (c *Client) Posts(ctx context.Context, page PageParams) (Page[Post], error) {
	return decode[Page[Post]](c.get(ctx, "/posts", page.query()))
}

// Post returns one public post. Scope: posts:read.
func (c *Client) Post(ctx context.Context, id string) (Post, error) {
	return decode[Post](c.getByID(ctx, "/posts/", id))
}

// PostsFor is Posts with Reacted filled for the member with that email.
// Scopes: posts:read and posts:write. An email that is no member reads as
// nobody. The email travels in a header, never in a URL.
func (c *Client) PostsFor(ctx context.Context, email string, page PageParams) (Page[Post], error) {
	return decode[Page[Post]](c.do(ctx, http.MethodGet, "/posts", page.query(), nil, email))
}

// PostFor is Post with Reacted filled for the member with that email.
func (c *Client) PostFor(ctx context.Context, email, id string) (Post, error) {
	if !isUUID(id) {
		return Post{}, notUUID()
	}
	return decode[Post](c.do(ctx, http.MethodGet, "/posts/"+id, nil, nil, email))
}

// Reply is one published reply to a public post. ParentID is set on a reply
// to another reply. There is no account ID of the author.
type Reply struct {
	ID         string    `json:"id"`
	ParentID   *string   `json:"parent_id"`
	Body       string    `json:"body"` // plain text
	AuthorName string    `json:"author_name"`
	CreatedAt  time.Time `json:"created_at"`
}

// Replies lists the published replies of one public post, oldest first.
// Scope: posts:read.
func (c *Client) Replies(ctx context.Context, postID string, page PageParams) (Page[Reply], error) {
	if !isUUID(postID) {
		return Page[Reply]{}, notUUID()
	}
	return decode[Page[Reply]](c.get(ctx, "/posts/"+postID+"/replies", page.query()))
}

// Receipt answers a post or reply written through the API.
type Receipt struct {
	ID string `json:"id"`
	// Status is "published", or "pending_review" in a space that reviews
	// first: the item is in no list until a manager approves it.
	Status string `json:"status"`
}

// Reaction is the state of a post after a member reacted or took it back.
type Reaction struct {
	Reacted       bool `json:"reacted"`
	ReactionCount int  `json:"reaction_count"`
}

// The methods below act as a member. Scope: posts:write (Join: members:join),
// which Riung grants per space on request.
//
// The key names you, not the person, so each call names the person by email.
// Pass only the email of the person signed in to your own app, only an email
// you have verified, and only for an action that person asked for: the
// result appears in Riung under that person's name. Riung acts as the active
// member whose account verified the same email (ErrNotMember otherwise), and
// the rules of the space apply as in the Riung app (ErrForbidden when the
// space does not let that member do it).

// CreatePost publishes a public post. requestID, a UUID of your own or "",
// makes a retry safe: the same ID never publishes twice.
func (c *Client) CreatePost(ctx context.Context, email, body, requestID string) (Receipt, error) {
	return decode[Receipt](c.write(ctx, http.MethodPost, "/posts", writeBody{Email: email, Body: &body, RequestID: requestID}))
}

// CreateReply replies to a public post.
func (c *Client) CreateReply(ctx context.Context, email, postID, body, requestID string) (Receipt, error) {
	if !isUUID(postID) {
		return Receipt{}, notUUID()
	}
	return decode[Receipt](c.write(ctx, http.MethodPost, "/posts/"+postID+"/replies", writeBody{Email: email, Body: &body, RequestID: requestID}))
}

// SetReaction reacts to a public post, or takes the reaction back. Sending
// the same state twice changes nothing.
func (c *Client) SetReaction(ctx context.Context, email, postID string, reacted bool) (Reaction, error) {
	if !isUUID(postID) {
		return Reaction{}, notUUID()
	}
	return decode[Reaction](c.write(ctx, http.MethodPut, "/posts/"+postID+"/reaction", writeBody{Email: email, Reacted: &reacted}))
}

// Join adds the Riung account that verified the email to the space, when the
// space is open to join. It never creates an account: ErrNoAccount tells the
// person to create one on Riung first, and so reveals whether an email is on
// Riung. ErrJoinNotOpen: the space admits by approval or invitation, or is
// full. A person who is already a member gets the same answer as a new one.
func (c *Client) Join(ctx context.Context, email string) (Membership, error) {
	return decode[Membership](c.write(ctx, http.MethodPost, "/members/join", writeBody{Email: email}))
}

type writeBody struct {
	Email     string  `json:"email"`
	Body      *string `json:"body,omitempty"`
	Reacted   *bool   `json:"reacted,omitempty"`
	RequestID string  `json:"request_id,omitempty"`
}

func (c *Client) write(ctx context.Context, method, path string, body writeBody) (json.RawMessage, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("riung: %w", err)
	}
	return c.do(ctx, method, path, nil, payload, "")
}

func notUUID() error {
	return &Error{Status: http.StatusNotFound, Code: "NOT_FOUND", Message: "id is not a UUID"}
}

// Announcements lists general announcements, pinned first, then newest.
// Scope: announcements:read.
func (c *Client) Announcements(ctx context.Context, page PageParams) (Page[Announcement], error) {
	return decode[Page[Announcement]](c.get(ctx, "/announcements", page.query()))
}

// Announcement returns one general announcement. Scope: announcements:read.
func (c *Client) Announcement(ctx context.Context, id string) (Announcement, error) {
	return decode[Announcement](c.getByID(ctx, "/announcements/", id))
}

// Membership answers whether an email belongs to an active member of the
// space. Member is nil when it does not.
type Membership struct {
	IsMember bool    `json:"member"`
	Member   *Member `json:"membership"`
}

// LookupMember asks whether email belongs to an active member of the space.
// Scope: members:lookup, which Riung grants per space on request.
//
// Pass only the email of the person signed in to your own app, and only an
// email you have verified. "Not a member" is the same answer whether or not
// the email has a Riung account. Riung allows 30 lookups per key per minute,
// so cache the answer. The email travels in the request body, never in a URL.
func (c *Client) LookupMember(ctx context.Context, email string) (Membership, error) {
	return decode[Membership](c.lookupMember(ctx, email))
}

func (c *Client) lookupMember(ctx context.Context, email string) (json.RawMessage, error) {
	body, err := json.Marshal(struct {
		Email string `json:"email"`
	}{email})
	if err != nil {
		return nil, fmt.Errorf("riung: %w", err)
	}
	return c.do(ctx, http.MethodPost, "/members/lookup", nil, body, "")
}

// RateLimit is the quota state of the key, as of the last answer.
type RateLimit struct {
	Limit     int           // requests allowed per minute
	Remaining int           // requests left in the current minute
	Reset     time.Duration // time until the quota resets
}

// RateLimit returns the rate-limit headers of the last answer that carried
// them. The boolean is false until one has been seen.
func (c *Client) RateLimit() (RateLimit, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.rate, c.hasRate
}

func (p PageParams) query() url.Values {
	query := url.Values{}
	if p.Limit != 0 {
		query.Set("limit", strconv.Itoa(p.Limit))
	}
	if p.Offset != 0 {
		query.Set("offset", strconv.Itoa(p.Offset))
	}
	if p.Query != "" {
		query.Set("q", p.Query)
	}
	return query
}

func decode[T any](raw json.RawMessage, err error) (T, error) {
	var value T
	if err != nil {
		return value, err
	}
	if err := json.Unmarshal(raw, &value); err != nil {
		return value, fmt.Errorf("riung: decode results: %w", err)
	}
	return value, nil
}

// getByID answers NOT_FOUND without a request when id is not a UUID, so
// nothing but a UUID is ever placed in an upstream path.
func (c *Client) getByID(ctx context.Context, prefix, id string) (json.RawMessage, error) {
	if !isUUID(id) {
		return nil, notUUID()
	}
	return c.get(ctx, prefix+id, nil)
}

func isUUID(id string) bool {
	if len(id) != 36 {
		return false
	}
	for i := 0; i < len(id); i++ {
		ch := id[i]
		switch {
		case i == 8 || i == 13 || i == 18 || i == 23:
			if ch != '-' {
				return false
			}
		case ch >= '0' && ch <= '9', ch >= 'a' && ch <= 'f', ch >= 'A' && ch <= 'F':
		default:
			return false
		}
	}
	return true
}

func (c *Client) get(ctx context.Context, path string, query url.Values) (json.RawMessage, error) {
	return c.do(ctx, http.MethodGet, path, query, nil, "")
}

// do performs one request under /open/v1 and returns the `results` value of
// the envelope. Every request is built from scratch: only the key, in the
// Authorization header, the given query, the given JSON body and, when set,
// userEmail in the Riung-User-Email header leave this process.
func (c *Client) do(ctx context.Context, method, path string, query url.Values, body []byte, userEmail string) (json.RawMessage, error) {
	target := c.baseURL + "/open/v1" + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	var payload io.Reader
	if body != nil {
		payload = bytes.NewReader(body)
	}
	request, err := http.NewRequestWithContext(ctx, method, target, payload)
	if err != nil {
		return nil, fmt.Errorf("riung: %w", err)
	}
	request.Header.Set("Authorization", "Bearer "+c.key)
	request.Header.Set("Accept", "application/json")
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if userEmail != "" {
		request.Header.Set("Riung-User-Email", userEmail)
	}

	response, err := c.http.Do(request)
	if err != nil {
		return nil, fmt.Errorf("riung: %w", err)
	}
	defer response.Body.Close()
	c.recordRate(response.Header)

	answer, err := io.ReadAll(io.LimitReader(response.Body, maxBody))
	if err != nil {
		return nil, fmt.Errorf("riung: read answer: %w", err)
	}
	var envelope struct {
		Results json.RawMessage `json:"results"`
		Meta    struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		} `json:"meta"`
	}
	decodeErr := json.Unmarshal(answer, &envelope)

	if response.StatusCode != http.StatusOK {
		// The body of a failure may not be an envelope (a gateway page, for example).
		apiError := &Error{
			Status:     response.StatusCode,
			Code:       envelope.Meta.Error.Code,
			Message:    envelope.Meta.Error.Message,
			RetryAfter: retryAfter(response.Header.Get("Retry-After")),
		}
		if apiError.Message == "" {
			apiError.Message = http.StatusText(response.StatusCode)
		}
		return nil, apiError
	}
	if decodeErr != nil {
		return nil, fmt.Errorf("riung: decode answer: %w", decodeErr)
	}
	return envelope.Results, nil
}

func (c *Client) recordRate(header http.Header) {
	limit, err := strconv.Atoi(header.Get("X-RateLimit-Limit"))
	if err != nil {
		return
	}
	remaining, _ := strconv.Atoi(header.Get("X-RateLimit-Remaining"))
	reset, _ := strconv.Atoi(header.Get("X-RateLimit-Reset"))
	c.mu.Lock()
	c.rate = RateLimit{Limit: limit, Remaining: remaining, Reset: time.Duration(reset) * time.Second}
	c.hasRate = true
	c.mu.Unlock()
}

// retryAfter reads a Retry-After header: seconds, or an HTTP date.
func retryAfter(value string) time.Duration {
	if seconds, err := strconv.Atoi(value); err == nil && seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil {
		if wait := time.Until(at); wait > 0 {
			return wait
		}
	}
	return 0
}

// Error is a failure answered by the Riung Open API. Match it with errors.Is
// and the Err* values, or read it with errors.As.
type Error struct {
	Status     int           // HTTP status
	Code       string        // meta.error.code, for example NOT_FOUND; empty when the answer had none
	Message    string        // meta.error.message
	RetryAfter time.Duration // Retry-After header; zero when absent
}

func (e *Error) Error() string {
	return fmt.Sprintf("riung: %d %s: %s", e.Status, e.Code, e.Message)
}

// Is reports whether target is the Err* value of this error's HTTP status
// and, where one status has several meanings, its code.
func (e *Error) Is(target error) bool {
	switch target {
	case ErrUnauthenticated:
		return e.Status == http.StatusUnauthorized
	case ErrNotMember:
		return e.Code == "NOT_A_MEMBER"
	case ErrForbidden:
		return e.Code == "FORBIDDEN"
	case ErrInsufficientScope:
		// Every other 403 is about the key: its scope or its access.
		return e.Status == http.StatusForbidden && e.Code != "NOT_A_MEMBER" && e.Code != "FORBIDDEN"
	case ErrNoAccount:
		return e.Code == "ACCOUNT_NOT_FOUND"
	case ErrNotFound:
		return e.Status == http.StatusNotFound && e.Code != "ACCOUNT_NOT_FOUND"
	case ErrJoinNotOpen:
		return e.Code == "JOIN_NOT_OPEN"
	case ErrContentRejected:
		return e.Code == "CONTENT_REJECTED"
	case ErrInvalid:
		return e.Status == http.StatusUnprocessableEntity && e.Code != "CONTENT_REJECTED"
	case ErrRateLimited:
		return e.Status == http.StatusTooManyRequests
	case ErrUnavailable:
		return e.Status == http.StatusServiceUnavailable
	}
	return false
}

// Values for errors.Is(err, ...) on an error returned by a Client.
var (
	ErrUnauthenticated   = errors.New("riung: unauthenticated")     // 401: key missing, unknown, revoked or expired
	ErrInsufficientScope = errors.New("riung: insufficient scope")  // 403: the key lacks the scope of the endpoint
	ErrNotFound          = errors.New("riung: not found")           // 404
	ErrRateLimited       = errors.New("riung: rate limited")        // 429: see Error.RetryAfter
	ErrUnavailable       = errors.New("riung: service unavailable") // 503

	// Answers to acting as a member.
	ErrNotMember       = errors.New("riung: not a member")           // 403 NOT_A_MEMBER: no active member verified the email
	ErrForbidden       = errors.New("riung: not allowed")            // 403 FORBIDDEN: the space does not let this member do it
	ErrNoAccount       = errors.New("riung: no account")             // 404 ACCOUNT_NOT_FOUND: Join for an email without an account
	ErrJoinNotOpen     = errors.New("riung: space not open to join") // 409 JOIN_NOT_OPEN
	ErrContentRejected = errors.New("riung: content rejected")       // 422 CONTENT_REJECTED: refused by content screening
	ErrInvalid         = errors.New("riung: invalid request")        // 422: empty or too long text, bad page
)
