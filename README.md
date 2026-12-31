# riung-go

Go package for partners of the [Riung](https://riung.app) Open API: a typed client, and a proxy handler that lets your own apps read your space's data through **your** backend.

```
your app  ->  your backend (this package, holds the key)  ->  Riung Open API
```

**The API key stays on your server.** Your app never calls Riung and a key never ships in an app, a web page or a URL. Standard library only, no dependencies.

## Install

```
go get github.com/riung-app/riung-go
```

Requires Go 1.26 or newer.

## Environment variables

| Variable | Required | Meaning |
| --- | --- | --- |
| `RIUNG_API_KEY` | yes | The key of your space, `riung_live_...`. Created in the space's API menu and shown once. |
| `RIUNG_API_URL` | no | Base URL of the API. Default `https://api.lokio.link`. Must be HTTPS; plain HTTP is accepted for a loopback host only. |

The package does not read the environment itself; your `main` does, as below.

## Example

A complete server that mounts the proxy under `/riung`, behind your own user check:

```go
package main

import (
	"errors"
	"log"
	"net/http"
	"os"

	riung "github.com/riung-app/riung-go"
)

func main() {
	var options []riung.Option
	if baseURL := os.Getenv("RIUNG_API_URL"); baseURL != "" {
		options = append(options, riung.WithBaseURL(baseURL))
	}
	client, err := riung.NewClient(os.Getenv("RIUNG_API_KEY"), options...)
	if err != nil {
		log.Fatal(err)
	}

	mux := http.NewServeMux()
	// GET /riung/space, /riung/members, /riung/events, ...
	mux.Handle("/riung/", http.StripPrefix("/riung", riung.NewHandler(client, authorize)))

	log.Fatal(http.ListenAndServe(":8090", mux))
}

// authorize returns nil only for a signed-in user of YOUR app. Replace the
// body with your own session or token check.
func authorize(r *http.Request) error {
	if !validSession(r.Header.Get("Authorization")) {
		return errors.New("no valid session")
	}
	return nil
}

func validSession(authorization string) bool {
	// Verify your own session token or JWT here.
	return false
}
```

`authorize` runs for every request, before anything is sent to Riung. If your server already has an auth middleware, wrap the handler with it and let `authorize` read what the middleware stored in the request context.

## Typed client

Use the client directly for server-side work:

```go
ctx := context.Background()

space, err := client.Space(ctx)
members, err := client.Members(ctx, riung.PageParams{Limit: 50, Offset: 0})
events, err := client.Events(ctx, riung.PageParams{})
event, err := client.Event(ctx, eventID)
announcements, err := client.Announcements(ctx, riung.PageParams{})
announcement, err := client.Announcement(ctx, announcementID)
posts, err := client.Posts(ctx, riung.PageParams{}) // scope posts:read
post, err := client.Post(ctx, postID)
membership, err := client.LookupMember(ctx, "person@example.com") // scope members:lookup
```

`Space`, `Event` and `Announcement` carry `URL`, a link that opens the item in Riung: the Riung app when it is installed, the web page otherwise. It is nil when the space has no public page. Use it as given and open it in the system browser, not in a web view.

Lists return `riung.Page[T]` with `Items`, `Total`, `Limit` and `Offset`. A zero `Limit` means the API default (20); the maximum is 100.

Errors answered by Riung are `*riung.Error` (`Status`, `Code`, `Message`, `RetryAfter`):

```go
event, err := client.Event(ctx, id)
switch {
case errors.Is(err, riung.ErrNotFound):
	// 404
case errors.Is(err, riung.ErrRateLimited):
	var apiError *riung.Error
	errors.As(err, &apiError)
	time.Sleep(apiError.RetryAfter)
case errors.Is(err, riung.ErrUnauthenticated), errors.Is(err, riung.ErrInsufficientScope):
	// 401 / 403: the key is wrong, revoked, or lacks the scope
case errors.Is(err, riung.ErrUnavailable):
	// 503
}
```

`client.RateLimit()` returns the quota headers of the last answer (120 requests per key per minute).

Options: `riung.WithBaseURL(url)`, `riung.WithHTTPClient(httpClient)` (default: 10 s timeout, redirects not followed).

## Proxy routes

Paths are relative to where the handler is mounted. Every route is `GET`.

| Route | Answer (status 200) | Riung scope |
| --- | --- | --- |
| `/space` | the space | `space:read` |
| `/members?limit=&offset=` | page of members | `members:read` |
| `/events?limit=&offset=` | page of events | `events:read` |
| `/events/{eventId}` | one event | `events:read` |
| `/announcements?limit=&offset=` | page of announcements | `announcements:read` |
| `/announcements/{announcementId}` | one announcement | `announcements:read` |
| `/posts?limit=&offset=` | page of public posts of the space feed | `posts:read` |
| `/posts/{postId}` | one public post | `posts:read` |
| `/membership` | whether the signed-in user is a member | `members:lookup` |

- The body is the Riung `results` value itself, without the envelope. Field names are those of the Riung Open API (`snake_case`).
- A page is `{"items":[...],"total":41,"limit":20,"offset":0}`.
- `limit` is 1 to 100 (default 20), `offset` is 0 to 100000 (default 0). They are checked before Riung is called.
- IDs are UUIDs. Anything else is answered 404 without a call to Riung.

## Feed

`/posts` serves the public posts of the space feed, pinned first, then newest. Posts for members only never leave Riung, and replies are counted (`reply_count`), not sent.

- `feed_open` on `/space` says whether the feed is on and open to the public. When it is false, `/posts` answers an empty page; show something else on your home screen, for example upcoming events.
- `images[].url` is a signed link that stops working about an hour after the answer. Show it, do not store it.
- A post has no page of its own: its `url` opens the space.

## Membership of the signed-in user

`GET /membership` tells your app whether the person using it is a member of the space, so it can show a "join on Riung" screen to everyone else. It is off until you pass `riung.WithMembership`:

```go
handler := riung.NewHandler(client, authorize, riung.WithMembership(emailOf))

// emailOf returns the VERIFIED email of the user who makes the request, read
// from your own session. Never read it from the query, the body or a header
// the app controls.
func emailOf(r *http.Request) (string, error) {
	user, ok := sessionUser(r) // your own session lookup
	if !ok {
		return "", errors.New("no session") // answered 401
	}
	return user.VerifiedEmail, nil // "" when unverified: answered as not a member
}
```

The answer is one of:

```json
{"member": true, "membership": {"id": "...", "name": "...", "roles": ["..."], "joined_at": "..."}}
{"member": false, "membership": null}
```

- The API key needs the `members:lookup` scope. Riung grants it per space; ask for it in your access request. Without it the route answers 502 `UPSTREAM_REJECTED`.
- "Not a member" is the same answer for a person without a Riung account, a person who has not joined the space, and an email the person has not verified on Riung.
- The route takes no parameter. The app cannot name an email, so one user cannot look up another person.
- The email goes to Riung in a request body. It is never written to a URL or a log line.
- Riung allows 30 lookups per key per minute. The proxy asks once per user per cache lifetime; if more than 30 different users open your app within one minute, some get 503 and should be treated as "membership unknown" until they retry.
- `riung.WithMembership` cannot be combined with `riung.PublicRead()`, which has no user.

## Proxy errors

Every failure has the body `{"error":{"code":"...","message":"..."}}`.

| Status | Code | When |
| --- | --- | --- |
| 401 | `UNAUTHENTICATED` | Your `authorize` function returned an error. Riung is not called. |
| 404 | `NOT_FOUND` | Unknown path, an ID that is not a UUID, Riung answered 404, `/members` in public mode, or `/membership` without `riung.WithMembership`. |
| 405 | `METHOD_NOT_ALLOWED` | Any method but `GET`. |
| 422 | `VALIDATION_ERROR` | Bad `limit` or `offset`. Riung is not called. |
| 502 | `UPSTREAM_REJECTED` | Riung answered 401 or 403: the key is wrong, revoked or lacks a scope. A fault of the server configuration; it is logged. |
| 502 | `UPSTREAM_ERROR` | Any other failure talking to Riung. It is logged. |
| 503 | `SERVICE_UNAVAILABLE` | Riung answered 429 or 503 and no cached answer exists. Carries `Retry-After` (seconds). |

## Cache

Each answer is kept in memory for 60 seconds per route and page, so your users share the Riung quota instead of spending it. When Riung answers 429 or 503, the last answer for that route and page is served if it is under one hour old.

- `riung.WithCacheTTL(5 * time.Minute)` changes the lifetime; `riung.WithCacheTTL(0)` disables the cache.
- The cache lives in the process (each instance of your server has its own) and holds at most 1000 entries.
- A member who hides from the directory, or a changed announcement, can stay visible for up to the cache lifetime, and for up to one hour while Riung is rate limiting or unavailable.

## Security notes

- **Keep the key on the server.** Load it from the environment or a secret store. Never put it in an app, a web page, a repository or a URL. If it leaks, rotate it in the space's API menu.
- The key is sent to Riung in the `Authorization` header only. This package never writes it to a URL, a log line, an error message or a response, and a printed `*riung.Client` does not show it.
- `riung.NewHandler` panics when `authorize` is nil. Serving without a user check needs the explicit `riung.PublicRead()` option (with a nil `authorize`), and in that mode `/members` always answers 404: member names are personal data and are served to signed-in users only.

  ```go
  // Events and announcements for anyone; no member list.
  public := riung.NewHandler(client, nil, riung.PublicRead())
  ```

- Nothing of the incoming request is forwarded to Riung: no header, no cookie, no query parameter except the checked `limit` and `offset`. Each upstream request is built from scratch.
- The error returned by `authorize` is never sent to the caller.
- With an `authorize` function, answers carry `Cache-Control: no-store`.
- **Put your own rate limit in front of the proxy.** The Riung quota (120 requests per key per minute) is shared by all your users. The cache absorbs repeated requests, but one caller asking for many different pages can spend the quota for everyone. This matters most with `riung.PublicRead()`, where anyone on the internet can call the proxy.
- Serve the proxy over HTTPS, like the rest of your API: your users' session tokens travel to it.
- The API is read-only. The proxy does not add CORS headers; add them in your own middleware if a browser app calls it.
- Member data holds a membership ID, name, role names and join date. Riung never returns email addresses, phone numbers or dues data.
