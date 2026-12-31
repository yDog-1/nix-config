package project

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type graphql struct {
	client          *http.Client
	endpoint, token string
	pause           func(context.Context, time.Duration) error
	remaining       int
}

func New(token, runtime string) *GitHub {
	c := &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return &GitHub{g: graphql{client: c, endpoint: "https://api.github.com/graphql", token: token, remaining: 1500, pause: pause}, runtime: runtime}
}

func pause(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// read accepts only the fixed query documents defined by this package.
func (g *graphql) read(ctx context.Context, operation, query string, vars map[string]any, out any) error {
	if after, ok := strings.CutPrefix(query, "query"); !ok || !strings.HasPrefix(strings.TrimSpace(after), "(") {
		return errors.New("Project transport only supports read queries")
	}
	raw, err := json.Marshal(map[string]any{"query": query, "variables": vars})
	if err != nil {
		return errors.New("cannot encode Project API operation")
	}
	for attempt := range 3 {
		if g.remaining <= 0 {
			return errors.New("GitHub request budget exhausted; snapshot incomplete")
		}
		g.remaining--
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.endpoint, bytes.NewReader(raw))
		if err != nil {
			return fmt.Errorf("%s: cannot build GitHub request", operation)
		}
		req.Header.Set("Authorization", "Bearer "+g.token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/vnd.github+json")
		resp, err := g.client.Do(req)
		transient := err != nil
		throttled := false
		delay := time.Duration(1<<attempt) * time.Second
		if err == nil {
			body, readErr := io.ReadAll(io.LimitReader(resp.Body, (4<<20)+1))
			resp.Body.Close()
			var msg struct {
				Data   json.RawMessage
				Errors []struct{ Type, Message string }
			}
			throttled = resp.StatusCode == 429 || resp.Header.Get("X-RateLimit-Remaining") == "0" ||
				(resp.StatusCode == 403 && (resp.Header.Get("Retry-After") != "" || bytes.Contains(bytes.ToLower(body), []byte("rate limit"))))
			transient = throttled || resp.StatusCode >= 500 || readErr != nil
			if resp.StatusCode == 200 && readErr == nil && len(body) <= 4<<20 && json.Unmarshal(body, &msg) == nil {
				if len(msg.Errors) == 0 && len(msg.Data) > 0 && string(msg.Data) != "null" && json.Unmarshal(msg.Data, out) == nil {
					return nil
				}
				for _, e := range msg.Errors {
					throttled = throttled || e.Type == "RATE_LIMITED" || strings.Contains(strings.ToLower(e.Message), "rate limit")
					transient = transient || throttled || e.Type == "SERVICE_UNAVAILABLE" || e.Type == "INTERNAL"
				}
			}
			if throttled {
				// GitHub asks for at least one minute for secondary limits without
				// Retry-After. Defer to the next timer rather than retrying early.
				delay = time.Minute
				if s := resp.Header.Get("Retry-After"); s != "" {
					if n, err := strconv.Atoi(s); err == nil && n >= 0 && n <= 3600 {
						delay = max(time.Second, time.Duration(n)*time.Second)
					} else if t, err := http.ParseTime(s); err == nil {
						delay = max(time.Second, time.Until(t))
					}
				}
				if resp.Header.Get("X-RateLimit-Remaining") == "0" {
					if n, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
						delay = max(delay, time.Until(time.Unix(n, 0))+time.Second)
					}
				}
			}
		}
		if !transient {
			return fmt.Errorf("%s: GitHub data missing, invalid or not permitted", operation)
		}
		if attempt == 2 || delay > 15*time.Second || g.pause(ctx, delay) != nil {
			if throttled {
				return fmt.Errorf("%s: GitHub rate limit; reconciliation deferred", operation)
			}
			return fmt.Errorf("%s: GitHub temporarily unavailable; reconciliation deferred", operation)
		}
	}
	return errors.New("GitHub request failed")
}

type pageInfo struct {
	HasNextPage *bool
	EndCursor   string
}
type connection[T any] struct {
	Nodes    []T
	PageInfo pageInfo
}

// No partial connection is returned to callers. Missing connections (even if
// the server responds with HTTP 200) are not evidence of an empty collection.
func collect[T any](first *connection[T], fetch func(any) (connection[T], error)) ([]T, error) {
	var result []T
	var cursor any
	seen := map[string]bool{}
	for n := range 100 {
		var p connection[T]
		var err error
		if n == 0 && first != nil {
			p = *first
		} else {
			p, err = fetch(cursor)
		}
		if err != nil {
			return nil, err
		}
		if p.Nodes == nil || p.PageInfo.HasNextPage == nil {
			return nil, errors.New("incomplete GitHub connection")
		}
		result = append(result, p.Nodes...)
		if !*p.PageInfo.HasNextPage {
			return result, nil
		}
		if p.PageInfo.EndCursor == "" || seen[p.PageInfo.EndCursor] || len(p.Nodes) == 0 {
			return nil, errors.New("invalid GitHub pagination")
		}
		seen[p.PageInfo.EndCursor] = true
		cursor = p.PageInfo.EndCursor
	}
	return nil, errors.New("GitHub page budget exhausted; snapshot incomplete")
}

const paging = `pageInfo{hasNextPage endCursor}`
const refFields = `id number repository{nameWithOwner}`

type GitHub struct {
	g       graphql
	runtime string
}
