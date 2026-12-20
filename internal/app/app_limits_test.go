package app

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/DIMO-Network/fetch-api/internal/config"
	"github.com/stretchr/testify/require"
)

// The handlers New returns carry the body cap and the per-subject rate limit,
// with separate buckets for /query and /mcp. ClickHouse connects lazily, so no
// server is needed; none of these requests reach a resolver.
func TestNewWiresRequestLimits(t *testing.T) {
	iss := newTestIssuer(t)
	application, err := New(config.Settings{
		TokenExchangeIssuer:       iss.srv.URL,
		TokenExchangeJWTKeySetURL: iss.srv.URL + "/keys",
		SubjectRateLimitPerSecond: "1",
		SubjectRateLimitBurst:     "1",
	})
	require.NoError(t, err)

	post := func(h http.Handler, path, tok, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		if tok != "" {
			r.Header.Set("Authorization", "Bearer "+tok)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	const typename = `{"query":"{ __typename }"}`
	big := `{"query":"{ __typename }","variables":{"x":"` + strings.Repeat("a", maxGraphQLBodyBytes) + `"}}`

	for _, ep := range []struct {
		path string
		h    http.Handler
	}{{"/query", application.Handler}, {"/mcp", application.MCPHandler}} {
		t.Run(ep.path, func(t *testing.T) {
			require.Equal(t, http.StatusRequestEntityTooLarge, post(ep.h, ep.path, "", big).Code)

			// Each endpoint has its own buckets, so license A starts fresh on both.
			tokA := iss.token(t, licenseA, vehicle1)
			require.NotEqual(t, http.StatusTooManyRequests, post(ep.h, ep.path, tokA, typename).Code)
			w := post(ep.h, ep.path, tokA, typename)
			require.Equal(t, http.StatusTooManyRequests, w.Code)
			require.JSONEq(t, rateLimitedBody, w.Body.String())

			// License B is unaffected by A's spent bucket.
			require.NotEqual(t, http.StatusTooManyRequests, post(ep.h, ep.path, iss.token(t, licenseB, vehicle1), typename).Code)
		})
	}

	// The query handler serves a normal request end to end (a license whose
	// /query bucket is still full).
	w := post(application.Handler, "/query", iss.token(t, "0x3333333333333333333333333333333333333333", vehicle2), typename)
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Body.String(), `"__typename":"Query"`)
}
