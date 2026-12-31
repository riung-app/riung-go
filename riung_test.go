package riung

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testKey = "riung_live_0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	eventID = "0b9f6a4e-3c1d-4b7a-9a52-6d0c2f1e8a11"
)

// fakeRiung is a stand-in for the Riung Open API that records what it receives.
type fakeRiung struct {
	mu       sync.Mutex
	requests []*http.Request
	respond  http.HandlerFunc
}

func newFake(t *testing.T, respond http.HandlerFunc) (*fakeRiung, *Client) {
	t.Helper()
	fake := &fakeRiung{respond: respond}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fake.mu.Lock()
		fake.requests = append(fake.requests, r)
		respond := fake.respond
		fake.mu.Unlock()
		respond(w, r)
	}))
	t.Cleanup(server.Close)
	client, err := NewClient(testKey, WithBaseURL(server.URL))
	if err != nil {
		t.Fatal(err)
	}
	return fake, client
}

func (f *fakeRiung) seen() []*http.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*http.Request(nil), f.requests...)
}

func (f *fakeRiung) setRespond(respond http.HandlerFunc) {
	f.mu.Lock()
	f.respond = respond
	f.mu.Unlock()
}

func success(results string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-RateLimit-Limit", "120")
		w.Header().Set("X-RateLimit-Remaining", "117")
		w.Header().Set("X-RateLimit-Reset", "42")
		io.WriteString(w, `{"status":"success","httpCode":"200001","results":`+results+`,"meta":{}}`)
	}
}

func failure(status int, code, message string, headers ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		for i := 0; i+1 < len(headers); i += 2 {
			w.Header().Set(headers[i], headers[i+1])
		}
		w.WriteHeader(status)
		io.WriteString(w, `{"status":"`+code+`","httpCode":"000","results":{},"meta":{"error":{"code":"`+code+`","message":"`+message+`"}}}`)
	}
}

const (
	spaceJSON = `{"id":"0b9f6a4e-3c1d-4b7a-9a52-6d0c2f1e8a11","slug":"alumni-durisawo","name":"Alumni Durisawo",
		"summary":"Ikatan alumni.","description":null,"logo_url":null,"cover_image_url":null,"type":"community",
		"verification_status":"verified","city":"Ponorogo","region":"Jawa Timur","country_code":"ID","timezone":"Asia/Jakarta",
		"url":"https://riung.app/id/entities/alumni-durisawo"}`
	memberJSON = `{"id":"11111111-1111-4111-8111-111111111111","name":"Raka","roles":["Ketua"],"joined_at":"2024-01-02T03:04:05Z"}`
	eventJSON  = `{"id":"0b9f6a4e-3c1d-4b7a-9a52-6d0c2f1e8a11","series_id":"22222222-2222-4222-8222-222222222222","title":"Reuni",
		"summary":null,"description":"Temu kangen","type":"gathering","visibility":"members","timezone":"Asia/Jakarta",
		"location_type":"offline","cover_image_url":null,"starts_at":"2027-01-10T09:00:00+07:00","ends_at":"2027-01-10T12:00:00+07:00","canceled":false}`
	announcementJSON = `{"id":"33333333-3333-4333-8333-333333333333","title":"Iuran","body":"Halo","pinned":true,
		"published_at":null,"updated_at":"2026-12-01T00:00:00Z"}`
)

func page(item string) string {
	return `{"items":[` + item + `],"total":41,"limit":5,"offset":10}`
}

func TestNewClientRefusesBadInput(t *testing.T) {
	for name, build := range map[string]func() (*Client, error){
		"empty key":    func() (*Client, error) { return NewClient("") },
		"wrong prefix": func() (*Client, error) { return NewClient("sk_live_abc") },
		"plain http":   func() (*Client, error) { return NewClient(testKey, WithBaseURL("http://api.lokio.link")) },
		"query in url": func() (*Client, error) { return NewClient(testKey, WithBaseURL("https://api.lokio.link?key=x")) },
	} {
		if _, err := build(); err == nil {
			t.Errorf("%s: want an error", name)
		} else if strings.Contains(err.Error(), "sk_live_abc") {
			t.Errorf("%s: error repeats the key", name)
		}
	}
	client, err := NewClient(testKey)
	if err != nil {
		t.Fatal(err)
	}
	if printed := client.String() + client.GoString(); strings.Contains(printed, testKey) {
		t.Errorf("printed client shows the key: %s", printed)
	}
}

func TestOperationsDecode(t *testing.T) {
	ctx := context.Background()
	fake, client := newFake(t, nil)

	fake.setRespond(success(spaceJSON))
	space, err := client.Space(ctx)
	if err != nil || space.Slug != "alumni-durisawo" || space.Description != nil || *space.City != "Ponorogo" || space.Timezone != "Asia/Jakarta" ||
		space.URL == nil || *space.URL != "https://riung.app/id/entities/alumni-durisawo" {
		t.Fatalf("Space = %+v, %v", space, err)
	}

	fake.setRespond(success(page(memberJSON)))
	members, err := client.Members(ctx, PageParams{Limit: 5, Offset: 10})
	if err != nil || members.Total != 41 || members.Limit != 5 || members.Offset != 10 || len(members.Items) != 1 ||
		members.Items[0].Roles[0] != "Ketua" || members.Items[0].JoinedAt.Year() != 2024 {
		t.Fatalf("Members = %+v, %v", members, err)
	}

	fake.setRespond(success(page(eventJSON)))
	events, err := client.Events(ctx, PageParams{})
	if err != nil || len(events.Items) != 1 || events.Items[0].SeriesID == "" || events.Items[0].LocationType != "offline" {
		t.Fatalf("Events = %+v, %v", events, err)
	}

	fake.setRespond(success(eventJSON))
	event, err := client.Event(ctx, eventID)
	if err != nil || event.Title != "Reuni" || event.Summary != nil || *event.Description != "Temu kangen" ||
		event.EndsAt.Sub(event.StartsAt) != 3*time.Hour || event.Canceled || event.URL != nil {
		t.Fatalf("Event = %+v, %v", event, err)
	}

	fake.setRespond(success(page(announcementJSON)))
	announcements, err := client.Announcements(ctx, PageParams{Limit: 5})
	if err != nil || len(announcements.Items) != 1 || !announcements.Items[0].Pinned {
		t.Fatalf("Announcements = %+v, %v", announcements, err)
	}

	fake.setRespond(success(announcementJSON))
	announcement, err := client.Announcement(ctx, "33333333-3333-4333-8333-333333333333")
	if err != nil || announcement.Body != "Halo" || announcement.PublishedAt != nil || announcement.UpdatedAt.IsZero() {
		t.Fatalf("Announcement = %+v, %v", announcement, err)
	}

	wantURLs := []string{
		"/open/v1/space",
		"/open/v1/members?limit=5&offset=10",
		"/open/v1/events",
		"/open/v1/events/" + eventID,
		"/open/v1/announcements?limit=5",
		"/open/v1/announcements/33333333-3333-4333-8333-333333333333",
	}
	requests := fake.seen()
	if len(requests) != len(wantURLs) {
		t.Fatalf("got %d requests, want %d", len(requests), len(wantURLs))
	}
	for i, request := range requests {
		if request.Method != http.MethodGet || request.URL.String() != wantURLs[i] {
			t.Errorf("request %d = %s %s, want GET %s", i, request.Method, request.URL, wantURLs[i])
		}
		if got := request.Header.Get("Authorization"); got != "Bearer "+testKey {
			t.Errorf("request %d: Authorization = %q", i, got)
		}
		if strings.Contains(request.URL.String(), "riung_live_") {
			t.Errorf("request %d: key in URL %s", i, request.URL)
		}
	}

	rate, ok := client.RateLimit()
	if !ok || rate != (RateLimit{Limit: 120, Remaining: 117, Reset: 42 * time.Second}) {
		t.Errorf("RateLimit = %+v, %v", rate, ok)
	}
}

func TestErrorsAreTyped(t *testing.T) {
	ctx := context.Background()
	fake, client := newFake(t, nil)
	for _, c := range []struct {
		respond  http.HandlerFunc
		sentinel error
		status   int
		code     string
		retry    time.Duration
	}{
		{failure(404, "NOT_FOUND", "no such event"), ErrNotFound, 404, "NOT_FOUND", 0},
		{failure(429, "RATE_LIMITED", "slow down", "Retry-After", "17"), ErrRateLimited, 429, "RATE_LIMITED", 17 * time.Second},
		{failure(401, "UNAUTHENTICATED", "invalid API key"), ErrUnauthenticated, 401, "UNAUTHENTICATED", 0},
		{failure(403, "INSUFFICIENT_SCOPE", "missing scope"), ErrInsufficientScope, 403, "INSUFFICIENT_SCOPE", 0},
		{failure(503, "SERVICE_UNAVAILABLE", "later"), ErrUnavailable, 503, "SERVICE_UNAVAILABLE", 0},
	} {
		fake.setRespond(c.respond)
		_, err := client.Event(ctx, eventID)
		var apiError *Error
		if !errors.As(err, &apiError) || !errors.Is(err, c.sentinel) {
			t.Fatalf("%s: err = %v", c.code, err)
		}
		if apiError.Status != c.status || apiError.Code != c.code || apiError.Message == "" || apiError.RetryAfter != c.retry {
			t.Errorf("%s: error = %+v", c.code, apiError)
		}
		if strings.Contains(err.Error(), testKey) {
			t.Errorf("%s: error shows the key", c.code)
		}
		for _, other := range []error{ErrNotFound, ErrRateLimited, ErrUnauthenticated, ErrInsufficientScope, ErrUnavailable} {
			if other != c.sentinel && errors.Is(err, other) {
				t.Errorf("%s: also matches %v", c.code, other)
			}
		}
	}

	// A failure that is not an envelope still maps by status.
	fake.setRespond(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "<html>bad gateway</html>", 503) })
	if _, err := client.Space(ctx); !errors.Is(err, ErrUnavailable) {
		t.Errorf("gateway page: err = %v", err)
	}

	// An id that is not a UUID never leaves the process.
	before := len(fake.seen())
	if _, err := client.Event(ctx, "../members"); !errors.Is(err, ErrNotFound) {
		t.Errorf("bad id: err = %v", err)
	}
	if len(fake.seen()) != before {
		t.Error("bad id reached Riung")
	}
}

// --- proxy handler ---

func allow(*http.Request) error { return nil }

func call(h http.Handler, method, target string, headers ...string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, target, nil)
	for i := 0; i+1 < len(headers); i += 2 {
		request.Header.Set(headers[i], headers[i+1])
	}
	recorder := httptest.NewRecorder()
	h.ServeHTTP(recorder, request)
	return recorder
}

func wantError(t *testing.T, recorder *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if recorder.Code != status || !strings.Contains(recorder.Body.String(), `{"error":{"code":"`+code+`","message":"`) {
		t.Errorf("got %d %s, want %d %s", recorder.Code, recorder.Body, status, code)
	}
}

func mustPanic(t *testing.T, name string, build func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Errorf("%s: want a panic", name)
		}
	}()
	build()
}

func TestHandlerRefusesWithoutAuthorize(t *testing.T) {
	_, client := newFake(t, success(spaceJSON))
	mustPanic(t, "nil authorize", func() { NewHandler(client, nil) })
	mustPanic(t, "authorize with PublicRead", func() { NewHandler(client, allow, PublicRead()) })
	mustPanic(t, "nil client", func() { NewHandler(nil, allow) })
}

func TestHandlerServesResultsWithoutEnvelope(t *testing.T) {
	fake, client := newFake(t, success(spaceJSON))
	// Mounted the documented way.
	mux := http.NewServeMux()
	mux.Handle("/riung/", http.StripPrefix("/riung", NewHandler(client, allow)))

	recorder := call(mux, "GET", "/riung/space")
	if recorder.Code != 200 || recorder.Body.String() != spaceJSON {
		t.Fatalf("got %d %s", recorder.Code, recorder.Body)
	}
	if got := recorder.Header().Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q", got)
	}

	fake.setRespond(success(eventJSON))
	if recorder := call(mux, "GET", "/riung/events/"+eventID); recorder.Code != 200 || recorder.Body.String() != eventJSON {
		t.Errorf("event: got %d %s", recorder.Code, recorder.Body)
	}
	wantError(t, call(mux, "GET", "/riung/nothing"), 404, "NOT_FOUND")
	wantError(t, call(mux, "GET", "/riung/events/not-a-uuid"), 404, "NOT_FOUND")
	if len(fake.seen()) != 2 {
		t.Errorf("unknown paths reached Riung: %d requests", len(fake.seen()))
	}

	fake.setRespond(failure(404, "NOT_FOUND", "no such announcement"))
	wantError(t, call(mux, "GET", "/riung/announcements/33333333-3333-4333-8333-333333333333"), 404, "NOT_FOUND")
}

func TestHandlerAuthorizeFailureNeverReachesRiung(t *testing.T) {
	fake, client := newFake(t, success(spaceJSON))
	h := NewHandler(client, func(*http.Request) error { return errors.New("session expired for user 42") })
	for _, path := range []string{"/space", "/members", "/events/" + eventID, "/nothing"} {
		recorder := call(h, "GET", path)
		wantError(t, recorder, 401, "UNAUTHENTICATED")
		if strings.Contains(recorder.Body.String(), "user 42") {
			t.Error("the authorize error leaked into the answer")
		}
	}
	if len(fake.seen()) != 0 {
		t.Errorf("Riung saw %d requests", len(fake.seen()))
	}
}

func TestHandlerMemberSearch(t *testing.T) {
	fake, client := newFake(t, success(page(memberJSON)))
	h := NewHandler(client, allow)
	// Trimmed, sent as one query value, and cached whatever the case.
	for _, target := range []string{"/members?q=%20Siti%20Am%26x%3D1%20", "/members?q=siti+am%26X%3D1"} {
		if recorder := call(h, "GET", target); recorder.Code != 200 {
			t.Fatalf("%s = %d %s", target, recorder.Code, recorder.Body)
		}
	}
	requests := fake.seen()
	if len(requests) != 1 || requests[0].URL.String() != "/open/v1/members?limit=20&q=Siti+Am%26x%3D1" {
		t.Fatalf("upstream = %d requests, %v", len(requests), requests)
	}
	wantError(t, call(h, "GET", "/members?q="+strings.Repeat("a", 101)), 422, "VALIDATION_ERROR")
	// Other lists do not search: q stays behind.
	call(h, "GET", "/events?q=kajian")
	if last := fake.seen()[len(fake.seen())-1]; last.URL.String() != "/open/v1/events?limit=20" {
		t.Fatalf("events upstream = %s", last.URL)
	}
}

func TestHandlerForwardsNothingOfTheIncomingRequest(t *testing.T) {
	fake, client := newFake(t, success(page(memberJSON)))
	h := NewHandler(client, allow)
	recorder := call(h, "GET", "/members?limit=7&offset=3&api_key=stolen&space=other&limit=99",
		"Authorization", "Bearer user-session-token",
		"Cookie", "session=abc",
		"X-Forwarded-For", "203.0.113.9",
		"X-Custom", "junk",
		"User-Agent", "PartnerApp/1.0")
	if recorder.Code != 200 {
		t.Fatalf("got %d %s", recorder.Code, recorder.Body)
	}
	requests := fake.seen()
	if len(requests) != 1 {
		t.Fatalf("Riung saw %d requests", len(requests))
	}
	upstream := requests[0]
	if upstream.URL.String() != "/open/v1/members?limit=7&offset=3" {
		t.Errorf("upstream URL = %s", upstream.URL)
	}
	if got := upstream.Header.Get("Authorization"); got != "Bearer "+testKey {
		t.Errorf("upstream Authorization = %q", got)
	}
	for _, name := range []string{"Cookie", "X-Forwarded-For", "X-Custom"} {
		if upstream.Header.Get(name) != "" {
			t.Errorf("header %s was forwarded", name)
		}
	}
	if strings.Contains(upstream.Header.Get("User-Agent"), "PartnerApp") {
		t.Error("User-Agent was forwarded")
	}
	if strings.Contains(recorder.Body.String()+recorder.Header().Get("Location"), "riung_live_") {
		t.Error("the key is in the answer")
	}
}

func TestHandlerValidatesPageBeforeCallingRiung(t *testing.T) {
	fake, client := newFake(t, success(page(eventJSON)))
	h := NewHandler(client, allow)
	for _, query := range []string{"limit=0", "limit=101", "limit=abc", "limit=", "limit=-1", "offset=-1", "offset=x", "offset=100001"} {
		wantError(t, call(h, "GET", "/events?"+query), 422, "VALIDATION_ERROR")
	}
	if len(fake.seen()) != 0 {
		t.Errorf("Riung saw %d requests", len(fake.seen()))
	}
	if recorder := call(h, "GET", "/events?limit=100&offset=0"); recorder.Code != 200 {
		t.Errorf("valid page: got %d %s", recorder.Code, recorder.Body)
	}
}

func TestHandlerPublicModeNeverServesMembers(t *testing.T) {
	fake, client := newFake(t, success(page(memberJSON)))
	h := NewHandler(client, nil, PublicRead())
	wantError(t, call(h, "GET", "/members"), 404, "NOT_FOUND")
	wantError(t, call(h, "GET", "/members?limit=5"), 404, "NOT_FOUND")
	if len(fake.seen()) != 0 {
		t.Errorf("Riung saw %d requests", len(fake.seen()))
	}
	fake.setRespond(success(page(eventJSON)))
	if recorder := call(h, "GET", "/events"); recorder.Code != 200 {
		t.Errorf("events: got %d %s", recorder.Code, recorder.Body)
	}
}

func TestHandlerCache(t *testing.T) {
	fake, client := newFake(t, success(page(eventJSON)))
	h := NewHandler(client, allow)

	first := call(h, "GET", "/events")
	// The default page and its explicit form share one entry.
	second := call(h, "GET", "/events?limit=20&offset=0")
	if first.Code != 200 || second.Body.String() != first.Body.String() || len(fake.seen()) != 1 {
		t.Fatalf("fresh answer not reused: %d requests", len(fake.seen()))
	}

	// Once the entry is older than the TTL, Riung is asked again; a 429 or a
	// 503 is then answered from the cache.
	inner := h.(*handler)
	inner.mu.Lock()
	for key, entry := range inner.cache {
		entry.at = time.Now().Add(-2 * time.Minute)
		inner.cache[key] = entry
	}
	inner.mu.Unlock()
	for _, respond := range []http.HandlerFunc{
		failure(429, "RATE_LIMITED", "slow down", "Retry-After", "30"),
		failure(503, "SERVICE_UNAVAILABLE", "later"),
	} {
		fake.setRespond(respond)
		before := len(fake.seen())
		recorder := call(h, "GET", "/events")
		if recorder.Code != 200 || recorder.Body.String() != first.Body.String() {
			t.Errorf("stale answer not served: %d %s", recorder.Code, recorder.Body)
		}
		if len(fake.seen()) != before+1 {
			t.Error("Riung was not asked again after the TTL")
		}
	}

	// Nothing cached for this page: 503 with Retry-After.
	fake.setRespond(failure(429, "RATE_LIMITED", "slow down", "Retry-After", "30"))
	recorder := call(h, "GET", "/events?offset=20")
	wantError(t, recorder, 503, "SERVICE_UNAVAILABLE")
	if got := recorder.Header().Get("Retry-After"); got != "30" {
		t.Errorf("Retry-After = %q", got)
	}
	fake.setRespond(failure(503, "SERVICE_UNAVAILABLE", "later"))
	recorder = call(h, "GET", "/events?offset=40")
	wantError(t, recorder, 503, "SERVICE_UNAVAILABLE")
	if recorder.Header().Get("Retry-After") == "" {
		t.Error("503 without Retry-After")
	}
}

func TestHandlerCacheDisabledAndCapped(t *testing.T) {
	fake, client := newFake(t, success(spaceJSON))
	h := NewHandler(client, allow, WithCacheTTL(0))
	call(h, "GET", "/space")
	call(h, "GET", "/space")
	if len(fake.seen()) != 2 {
		t.Errorf("disabled cache: Riung saw %d requests, want 2", len(fake.seen()))
	}

	capped := NewHandler(client, allow).(*handler)
	for i := 0; i < maxCacheEntries+10; i++ {
		capped.store(string(rune('a'+i%26))+strings.Repeat("x", i), []byte("{}"))
	}
	if len(capped.cache) > maxCacheEntries {
		t.Errorf("cache holds %d entries, cap is %d", len(capped.cache), maxCacheEntries)
	}
}

func TestHandlerUpstreamRejectionIsAServerFault(t *testing.T) {
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(io.Discard) })

	fake, client := newFake(t, nil)
	h := NewHandler(client, allow, WithCacheTTL(0))
	for _, respond := range []http.HandlerFunc{
		failure(401, "UNAUTHENTICATED", "invalid API key"),
		failure(403, "INSUFFICIENT_SCOPE", "missing scope"),
	} {
		fake.setRespond(respond)
		wantError(t, call(h, "GET", "/space"), 502, "UPSTREAM_REJECTED")
	}
	fake.setRespond(failure(500, "INTERNAL", "boom"))
	recorder := call(h, "GET", "/space")
	wantError(t, recorder, 502, "UPSTREAM_ERROR")

	if logged.Len() == 0 {
		t.Error("the rejection was not logged")
	}
	if strings.Contains(logged.String(), "riung_live_") || strings.Contains(recorder.Body.String(), "riung_live_") {
		t.Errorf("the key leaked: %s", logged.String())
	}
}

func TestHandlerOnlyGET(t *testing.T) {
	fake, client := newFake(t, success(spaceJSON))
	h := NewHandler(client, allow)
	for _, method := range []string{"POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS"} {
		recorder := call(h, method, "/space")
		if recorder.Code != 405 || recorder.Header().Get("Allow") != "GET" {
			t.Errorf("%s: got %d, Allow %q", method, recorder.Code, recorder.Header().Get("Allow"))
		}
	}
	if len(fake.seen()) != 0 {
		t.Errorf("Riung saw %d requests", len(fake.seen()))
	}
}

// --- member lookup ---

const (
	memberAnswer    = `{"member":true,"membership":` + memberJSON + `}`
	notMemberAnswer = `{"member":false,"membership":null}`
)

// lookupFake answers a lookup by the email in the request body and records
// each body it receives.
func lookupFake(bodies *[]string, mu *sync.Mutex) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		*bodies = append(*bodies, string(raw))
		mu.Unlock()
		if strings.Contains(string(raw), "raka@example.com") {
			success(memberAnswer)(w, r)
			return
		}
		success(notMemberAnswer)(w, r)
	}
}

func TestLookupMember(t *testing.T) {
	var bodies []string
	var mu sync.Mutex
	fake, client := newFake(t, lookupFake(&bodies, &mu))

	found, err := client.LookupMember(context.Background(), "raka@example.com")
	if err != nil || !found.IsMember || found.Member == nil || found.Member.Name != "Raka" {
		t.Fatalf("member: %+v, %v", found, err)
	}
	missing, err := client.LookupMember(context.Background(), "nobody@example.com")
	if err != nil || missing.IsMember || missing.Member != nil {
		t.Fatalf("not a member: %+v, %v", missing, err)
	}

	request := fake.seen()[0]
	if request.Method != http.MethodPost || request.URL.String() != "/open/v1/members/lookup" {
		t.Errorf("request = %s %s", request.Method, request.URL)
	}
	if request.Header.Get("Content-Type") != "application/json" || request.Header.Get("Authorization") != "Bearer "+testKey {
		t.Errorf("headers = %v", request.Header)
	}
	if bodies[0] != `{"email":"raka@example.com"}` {
		t.Errorf("body = %s", bodies[0])
	}

	fake.setRespond(failure(403, "INSUFFICIENT_SCOPE", "missing scope"))
	if _, err := client.LookupMember(context.Background(), "raka@example.com"); !errors.Is(err, ErrInsufficientScope) {
		t.Errorf("without the scope: err = %v", err)
	}
}

func TestHandlerMembership(t *testing.T) {
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(io.Discard) })

	var bodies []string
	var mu sync.Mutex
	fake, client := newFake(t, lookupFake(&bodies, &mu))

	// The email comes from the partner's session (here a header the test sets
	// to stand for it), never from what the app asks for.
	emailOf := func(r *http.Request) (string, error) {
		switch r.Header.Get("X-Test-Session") {
		case "raka":
			return " Raka@Example.com ", nil
		case "guest":
			return "guest@example.com", nil
		case "no-email":
			return "", nil
		}
		return "", errors.New("no session")
	}
	h := NewHandler(client, allow, WithMembership(emailOf))

	member := call(h, "GET", "/membership?email=victim@example.com", "X-Test-Session", "raka")
	if member.Code != 200 || member.Body.String() != memberAnswer {
		t.Fatalf("member: %d %s", member.Code, member.Body)
	}
	if got := member.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q", got)
	}
	if guest := call(h, "GET", "/membership", "X-Test-Session", "guest"); guest.Body.String() != notMemberAnswer {
		t.Errorf("guest: %s", guest.Body)
	}
	// Each user is asked once, then served from the cache; no user gets the
	// answer of another.
	call(h, "GET", "/membership", "X-Test-Session", "raka")
	if again := call(h, "GET", "/membership", "X-Test-Session", "guest"); again.Body.String() != notMemberAnswer {
		t.Errorf("guest got another user's answer: %s", again.Body)
	}
	if len(bodies) != 2 || bodies[0] != `{"email":"raka@example.com"}` || bodies[1] != `{"email":"guest@example.com"}` {
		t.Fatalf("upstream bodies = %q", bodies)
	}
	for _, request := range fake.seen() {
		if strings.Contains(request.URL.String(), "@") || strings.Contains(request.URL.String(), "victim") {
			t.Errorf("email in upstream URL: %s", request.URL)
		}
	}

	// No verified email: not a member, without asking Riung. No session: 401.
	if none := call(h, "GET", "/membership", "X-Test-Session", "no-email"); none.Code != 200 || none.Body.String() != notMemberAnswer {
		t.Errorf("no email: %d %s", none.Code, none.Body)
	}
	wantError(t, call(h, "GET", "/membership"), 401, "UNAUTHENTICATED")
	if len(bodies) != 2 {
		t.Errorf("Riung was asked %d times, want 2", len(bodies))
	}

	// A key without the scope is a server fault; the email stays out of logs.
	fake.setRespond(failure(403, "INSUFFICIENT_SCOPE", "missing scope"))
	uncached := NewHandler(client, allow, WithMembership(emailOf), WithCacheTTL(0))
	wantError(t, call(uncached, "GET", "/membership", "X-Test-Session", "raka"), 502, "UPSTREAM_REJECTED")
	if logged.Len() == 0 || strings.Contains(strings.ToLower(logged.String()), "raka@example.com") || strings.Contains(logged.String(), "riung_live_") {
		t.Errorf("log = %q", logged.String())
	}
}

func TestHandlerMembershipIsOptIn(t *testing.T) {
	fake, client := newFake(t, success(memberAnswer))
	wantError(t, call(NewHandler(client, allow), "GET", "/membership"), 404, "NOT_FOUND")
	if len(fake.seen()) != 0 {
		t.Errorf("Riung saw %d requests", len(fake.seen()))
	}
	mustPanic(t, "WithMembership with PublicRead", func() {
		NewHandler(client, nil, PublicRead(), WithMembership(func(*http.Request) (string, error) { return "", nil }))
	})
}

// --- posts ---

const postJSON = `{"id":"44444444-4444-4444-8444-444444444444","body":"Halo alumni","author_name":"Raka","category":null,
	"pinned":true,"published_at":"2026-12-30T08:00:00Z","images":[{"url":"https://cdn.example/a.jpg?sig=1"}],
	"reaction_count":3,"reply_count":2,"url":null}`

func TestPosts(t *testing.T) {
	ctx := context.Background()
	fake, client := newFake(t, success(page(postJSON)))

	posts, err := client.Posts(ctx, PageParams{Limit: 5, Offset: 10})
	if err != nil || len(posts.Items) != 1 || posts.Total != 41 {
		t.Fatalf("Posts = %+v, %v", posts, err)
	}
	post := posts.Items[0]
	if post.AuthorName != "Raka" || post.Category != nil || !post.Pinned || post.ReplyCount != 2 || post.ReactionCount != 3 ||
		len(post.Images) != 1 || post.Images[0].URL == "" || post.URL != nil || post.PublishedAt.IsZero() {
		t.Errorf("post = %+v", post)
	}

	fake.setRespond(success(postJSON))
	if one, err := client.Post(ctx, post.ID); err != nil || one.Body != "Halo alumni" {
		t.Errorf("Post = %+v, %v", one, err)
	}
	requests := fake.seen()
	if requests[0].URL.String() != "/open/v1/posts?limit=5&offset=10" || requests[1].URL.String() != "/open/v1/posts/"+post.ID {
		t.Errorf("URLs = %s, %s", requests[0].URL, requests[1].URL)
	}

	fake.setRespond(success(`{"id":"0b9f6a4e-3c1d-4b7a-9a52-6d0c2f1e8a11","slug":"s","name":"S","type":"community",
		"verification_status":"verified","timezone":"Asia/Jakarta","feed_open":true,"url":null}`))
	if space, err := client.Space(ctx); err != nil || !space.FeedOpen {
		t.Errorf("Space.FeedOpen = %+v, %v", space, err)
	}
}

func TestHandlerPosts(t *testing.T) {
	fake, client := newFake(t, success(page(postJSON)))
	// Public posts are served in public mode too.
	for name, h := range map[string]http.Handler{
		"authorized": NewHandler(client, allow),
		"public":     NewHandler(client, nil, PublicRead()),
	} {
		fake.setRespond(success(page(postJSON)))
		if list := call(h, "GET", "/posts?limit=5"); list.Code != 200 || list.Body.String() != page(postJSON) {
			t.Errorf("%s list: %d %s", name, list.Code, list.Body)
		}
		fake.setRespond(success(postJSON))
		if one := call(h, "GET", "/posts/44444444-4444-4444-8444-444444444444"); one.Code != 200 || one.Body.String() != postJSON {
			t.Errorf("%s item: %d %s", name, one.Code, one.Body)
		}
		wantError(t, call(h, "GET", "/posts?limit=0"), 422, "VALIDATION_ERROR")
		wantError(t, call(h, "GET", "/posts/not-a-uuid"), 404, "NOT_FOUND")
	}
	fake.setRespond(failure(404, "NOT_FOUND", "no such post"))
	wantError(t, call(NewHandler(client, allow), "GET", "/posts/55555555-5555-4555-8555-555555555555"), 404, "NOT_FOUND")
}

// --- member actions ---

const postID = "44444444-4444-4444-8444-444444444444"

// sent is one request as Riung received it.
type sent struct{ method, path, body, user string }

// recorder answers every request with results and keeps what it received.
func recorder(results string, seen *[]sent, mu *sync.Mutex) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		*seen = append(*seen, sent{r.Method, r.URL.String(), string(raw), r.Header.Get("Riung-User-Email")})
		mu.Unlock()
		success(results)(w, r)
	}
}

func TestMemberActions(t *testing.T) {
	ctx := context.Background()
	var seen []sent
	var mu sync.Mutex
	fake, client := newFake(t, recorder(`{"id":"`+postID+`","status":"pending_review"}`, &seen, &mu))

	receipt, err := client.CreatePost(ctx, "raka@example.com", "Halo", "55555555-5555-4555-8555-555555555555")
	if err != nil || receipt.ID != postID || receipt.Status != "pending_review" {
		t.Fatalf("CreatePost = %+v, %v", receipt, err)
	}
	if _, err := client.CreateReply(ctx, "raka@example.com", postID, "Hadir", ""); err != nil {
		t.Fatalf("CreateReply: %v", err)
	}
	fake.setRespond(recorder(`{"reacted":false,"reaction_count":2}`, &seen, &mu))
	if reaction, err := client.SetReaction(ctx, "raka@example.com", postID, false); err != nil || reaction.Reacted || reaction.ReactionCount != 2 {
		t.Fatalf("SetReaction = %+v, %v", reaction, err)
	}
	fake.setRespond(recorder(memberAnswer, &seen, &mu))
	if joined, err := client.Join(ctx, "raka@example.com"); err != nil || !joined.IsMember {
		t.Fatalf("Join = %+v, %v", joined, err)
	}
	fake.setRespond(recorder(page(`{"id":"66666666-6666-4666-8666-666666666666","parent_id":null,"body":"Hadir","author_name":"Ayu","created_at":"2026-12-30T09:00:00Z"}`), &seen, &mu))
	if replies, err := client.Replies(ctx, postID, PageParams{Limit: 5}); err != nil || len(replies.Items) != 1 || replies.Items[0].AuthorName != "Ayu" {
		t.Fatalf("Replies = %+v, %v", replies, err)
	}
	fake.setRespond(recorder(page(strings.Replace(postJSON, `"url":null`, `"reacted":true,"url":null`, 1)), &seen, &mu))
	if posts, err := client.PostsFor(ctx, "raka@example.com", PageParams{Limit: 5}); err != nil || !posts.Items[0].Reacted {
		t.Fatalf("PostsFor = %+v, %v", posts, err)
	}

	want := []sent{
		{"POST", "/open/v1/posts", `{"email":"raka@example.com","body":"Halo","request_id":"55555555-5555-4555-8555-555555555555"}`, ""},
		{"POST", "/open/v1/posts/" + postID + "/replies", `{"email":"raka@example.com","body":"Hadir"}`, ""},
		// reacted:false is sent, not dropped.
		{"PUT", "/open/v1/posts/" + postID + "/reaction", `{"email":"raka@example.com","reacted":false}`, ""},
		{"POST", "/open/v1/members/join", `{"email":"raka@example.com"}`, ""},
		{"GET", "/open/v1/posts/" + postID + "/replies?limit=5", "", ""},
		// The viewer travels in a header, never in the URL.
		{"GET", "/open/v1/posts?limit=5", "", "raka@example.com"},
	}
	if len(seen) != len(want) {
		t.Fatalf("Riung saw %d requests, want %d: %+v", len(seen), len(want), seen)
	}
	for i := range want {
		if seen[i] != want[i] {
			t.Errorf("request %d = %+v, want %+v", i, seen[i], want[i])
		}
	}

	// Nothing but a UUID is placed in a path.
	if _, err := client.SetReaction(ctx, "raka@example.com", "../space", true); !errors.Is(err, ErrNotFound) || len(seen) != len(want) {
		t.Errorf("bad id: err = %v, requests %d", err, len(seen))
	}
}

func TestMemberActionErrorsAreTyped(t *testing.T) {
	cases := []struct {
		status   int
		code     string
		is       error
		isNot    error
		describe string
	}{
		{403, "NOT_A_MEMBER", ErrNotMember, ErrInsufficientScope, "a person, not the key"},
		{403, "FORBIDDEN", ErrForbidden, ErrInsufficientScope, "a rule of the space, not the key"},
		{403, "INSUFFICIENT_SCOPE", ErrInsufficientScope, ErrNotMember, "the key"},
		{404, "ACCOUNT_NOT_FOUND", ErrNoAccount, ErrNotFound, "no account, not a missing item"},
		{404, "NOT_FOUND", ErrNotFound, ErrNoAccount, "a missing item"},
		{409, "JOIN_NOT_OPEN", ErrJoinNotOpen, ErrNotFound, "a closed space"},
		{422, "CONTENT_REJECTED", ErrContentRejected, ErrInvalid, "screening, not a bad body"},
		{422, "VALIDATION_ERROR", ErrInvalid, ErrContentRejected, "a bad body"},
	}
	for _, tc := range cases {
		_, client := newFake(t, failure(tc.status, tc.code, "refused"))
		_, err := client.CreatePost(context.Background(), "raka@example.com", "Halo", "")
		if !errors.Is(err, tc.is) || errors.Is(err, tc.isNot) {
			t.Errorf("%d %s (%s): err = %v", tc.status, tc.code, tc.describe, err)
		}
	}
}

func TestHandlerMemberActions(t *testing.T) {
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(io.Discard) })

	var seen []sent
	var mu sync.Mutex
	fake, client := newFake(t, recorder(`{"id":"`+postID+`","status":"published"}`, &seen, &mu))
	emailOf := func(r *http.Request) (string, error) {
		switch r.Header.Get("X-Test-Session") {
		case "raka":
			return " Raka@Example.com ", nil
		case "no-email":
			return "", nil
		}
		return "", errors.New("no session")
	}
	h := NewHandler(client, allow, WithMembership(emailOf), WithMemberActions())
	post := func(method, target, body string, headers ...string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, target, strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json; charset=utf-8")
		for i := 0; i+1 < len(headers); i += 2 {
			request.Header.Set(headers[i], headers[i+1])
		}
		response := httptest.NewRecorder()
		h.ServeHTTP(response, request)
		return response
	}

	// The email comes from the session; one the app sends is refused, not used.
	if created := post("POST", "/posts", `{"body":"Halo"}`, "X-Test-Session", "raka"); created.Code != 200 || !strings.Contains(created.Body.String(), `"status":"published"`) {
		t.Fatalf("post: %d %s", created.Code, created.Body)
	}
	wantError(t, post("POST", "/posts", `{"body":"Halo","email":"victim@example.com"}`, "X-Test-Session", "raka"), 422, "VALIDATION_ERROR")
	post("POST", "/posts/"+postID+"/replies", `{"body":"Hadir"}`, "X-Test-Session", "raka")
	post("PUT", "/posts/"+postID+"/reaction", `{"reacted":true}`, "X-Test-Session", "raka")
	post("POST", "/join", `{}`, "X-Test-Session", "raka")
	want := []sent{
		{"POST", "/open/v1/posts", `{"email":"raka@example.com","body":"Halo"}`, ""},
		{"POST", "/open/v1/posts/" + postID + "/replies", `{"email":"raka@example.com","body":"Hadir"}`, ""},
		{"PUT", "/open/v1/posts/" + postID + "/reaction", `{"email":"raka@example.com","reacted":true}`, ""},
		{"POST", "/open/v1/members/join", `{"email":"raka@example.com"}`, ""},
	}
	if len(seen) != len(want) {
		t.Fatalf("Riung saw %d requests, want %d: %+v", len(seen), len(want), seen)
	}
	for i := range want {
		if seen[i] != want[i] {
			t.Errorf("request %d = %+v, want %+v", i, seen[i], want[i])
		}
	}

	// Refused before Riung is asked.
	wantError(t, post("POST", "/posts", `{"body":"Halo"}`), 401, "UNAUTHENTICATED")
	wantError(t, post("POST", "/posts", `{"body":"Halo"}`, "X-Test-Session", "no-email"), 403, "NOT_A_MEMBER")
	wantError(t, post("POST", "/posts", `{}`, "X-Test-Session", "raka"), 422, "VALIDATION_ERROR")
	wantError(t, post("PUT", "/posts/"+postID+"/reaction", `{}`, "X-Test-Session", "raka"), 422, "VALIDATION_ERROR")
	wantError(t, post("POST", "/posts", `{"body":"Halo","request_id":"x"}`, "X-Test-Session", "raka"), 422, "VALIDATION_ERROR")
	// A plain HTML form cannot send JSON.
	wantError(t, post("POST", "/posts", `body=Halo`, "X-Test-Session", "raka", "Content-Type", "application/x-www-form-urlencoded"), 415, "UNSUPPORTED_MEDIA_TYPE")
	wantError(t, post("POST", "/posts/not-a-uuid/replies", `{"body":"Hadir"}`, "X-Test-Session", "raka"), 405, "METHOD_NOT_ALLOWED")
	wantError(t, post("DELETE", "/posts/"+postID, ``, "X-Test-Session", "raka"), 405, "METHOD_NOT_ALLOWED")
	if len(seen) != len(want) {
		t.Fatalf("a refused action reached Riung: %+v", seen[len(want):])
	}

	// Answers about the person pass through; a key fault is a server fault.
	for code, status := range map[string]int{"NOT_A_MEMBER": 403, "FORBIDDEN": 403, "ACCOUNT_NOT_FOUND": 404, "JOIN_NOT_OPEN": 409, "CONTENT_REJECTED": 422} {
		fake.setRespond(failure(status, code, "refused"))
		wantError(t, post("POST", "/join", `{}`, "X-Test-Session", "raka"), status, code)
	}
	fake.setRespond(failure(403, "INSUFFICIENT_SCOPE", "missing scope"))
	wantError(t, post("POST", "/posts", `{"body":"Halo"}`, "X-Test-Session", "raka"), 502, "UPSTREAM_REJECTED")
	fake.setRespond(failure(429, "RATE_LIMITED", "slow down", "Retry-After", "7"))
	limited := post("POST", "/posts", `{"body":"Halo"}`, "X-Test-Session", "raka")
	wantError(t, limited, 503, "SERVICE_UNAVAILABLE")
	if limited.Header().Get("Retry-After") != "7" {
		t.Errorf("Retry-After = %q", limited.Header().Get("Retry-After"))
	}
	if strings.Contains(strings.ToLower(logged.String()), "raka@example.com") || strings.Contains(logged.String(), "riung_live_") {
		t.Errorf("log = %q", logged.String())
	}
}

func TestHandlerMemberActionsFeed(t *testing.T) {
	var seen []sent
	var mu sync.Mutex
	fake, client := newFake(t, recorder(page(postJSON), &seen, &mu))
	emailOf := func(r *http.Request) (string, error) { return r.Header.Get("X-Test-Session") + "@example.com", nil }
	h := NewHandler(client, allow, WithMembership(emailOf), WithMemberActions())

	// The feed is read, and cached, per user: `reacted` differs between them.
	for _, user := range []string{"raka", "ayu", "raka"} {
		if list := call(h, "GET", "/posts?limit=5", "X-Test-Session", user); list.Code != 200 {
			t.Fatalf("%s: %d %s", user, list.Code, list.Body)
		}
	}
	if len(seen) != 2 || seen[0].user != "raka@example.com" || seen[1].user != "ayu@example.com" || seen[0].path != "/open/v1/posts?limit=5" {
		t.Fatalf("feed requests = %+v", seen)
	}
	// Replies are the same for everyone.
	call(h, "GET", "/posts/"+postID+"/replies", "X-Test-Session", "raka")
	call(h, "GET", "/posts/"+postID+"/replies", "X-Test-Session", "ayu")
	if len(seen) != 3 || seen[2].path != "/open/v1/posts/"+postID+"/replies?limit=20" || seen[2].user != "" {
		t.Fatalf("replies requests = %+v", seen[2:])
	}

	// A change is visible at once: the cache is dropped.
	fake.setRespond(recorder(`{"reacted":true,"reaction_count":4}`, &seen, &mu))
	request := httptest.NewRequest("PUT", "/posts/"+postID+"/reaction", strings.NewReader(`{"reacted":true}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Test-Session", "raka")
	h.ServeHTTP(httptest.NewRecorder(), request)
	fake.setRespond(recorder(page(postJSON), &seen, &mu))
	call(h, "GET", "/posts?limit=5", "X-Test-Session", "raka")
	if len(seen) != 5 {
		t.Fatalf("after a write the feed was served from the cache: %d requests", len(seen))
	}

	// Without the option nothing changes: no write route, no viewer.
	plain := NewHandler(client, allow, WithMembership(emailOf))
	wantError(t, call(plain, "POST", "/posts", "X-Test-Session", "raka"), 405, "METHOD_NOT_ALLOWED")
	call(plain, "GET", "/posts?limit=7", "X-Test-Session", "raka")
	if last := seen[len(seen)-1]; last.user != "" {
		t.Errorf("viewer sent without WithMemberActions: %+v", last)
	}
	mustPanic(t, "WithMemberActions without WithMembership", func() { NewHandler(client, allow, WithMemberActions()) })
}
