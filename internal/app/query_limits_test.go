package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/DIMO-Network/fetch-api/internal/graph"
	"github.com/DIMO-Network/fetch-api/pkg/eventrepo"
	"github.com/DIMO-Network/server-garage/pkg/mcpserver"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/lexer"
)

func postQuery(t *testing.T, h http.Handler, query string) *httptest.ResponseRecorder {
	t.Helper()
	body := fmt.Sprintf(`{"query":%q}`, query)
	req := httptest.NewRequest(http.MethodPost, "/query", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// limitsServer is the HTTP GraphQL server over a schema whose storage fails;
// none of these tests get as far as a resolver.
func limitsServer() http.Handler {
	return newGraphQLHandler(newExecutableSchema(eventrepo.New(failingConn{}, nil, nil, "", ""), nil, nil))
}

func limitsExecutor() mcpserver.GraphQLExecutor {
	return newMCPExecutor(newExecutableSchema(eventrepo.New(failingConn{}, nil, nil, "", ""), nil, nil))
}

// cappedQuery alternates aliases of two different fields under one object, so
// the aliases conflict pairwise and validation emits one error per pair.
func cappedQuery() string {
	var b strings.Builder
	b.WriteString(`{ latestIndex(did: "x") {`)
	for range 300 {
		b.WriteString(" a:indexKey a:__typename")
	}
	b.WriteString(" } }")
	return b.String()
}

func TestQueryLimits_TokenLimit(t *testing.T) {
	q := "{" + strings.Repeat("__typename ", maxQueryTokens) + "}"

	rec := postQuery(t, limitsServer(), q)
	require.Contains(t, rec.Body.String(), "exceeded token limit")

	_, err := limitsExecutor().Execute(context.Background(), q, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "exceeded token limit")
}

func TestQueryLimits_ValidationErrorCap(t *testing.T) {
	q := cappedQuery()
	const summary = "too many validation errors; only the first 20 are reported"

	rec := postQuery(t, limitsServer(), q)
	require.Less(t, rec.Body.Len(), 16<<10)
	require.Equal(t, 1, strings.Count(rec.Body.String(), summary))
	var resp struct {
		Errors []struct{ Message string }
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Len(t, resp.Errors, maxValidationErrors+1)
	require.Equal(t, summary, resp.Errors[maxValidationErrors].Message)
	require.Less(t, strings.Index(rec.Body.String(), "fields conflict"), strings.Index(rec.Body.String(), summary))

	_, err := limitsExecutor().Execute(context.Background(), q, nil)
	require.Error(t, err)
	require.Equal(t, maxValidationErrors, strings.Count(err.Error(), "conflict"))
	require.True(t, strings.HasSuffix(err.Error(), summary), err.Error())
}

func TestQueryLimits_BodyCap(t *testing.T) {
	h := limitBody(limitsServer())
	prefix := `{"query":"{ __typename }","variables":{"x":"`
	for _, size := range []int{maxGraphQLBodyBytes + 1, maxGraphQLBodyBytes * 2} {
		pad := strings.Repeat("a", size-len(prefix)-3)
		body := prefix + pad + `"}}`
		require.Greater(t, len(body), maxGraphQLBodyBytes)

		// Known length and chunked (unknown length) bodies are both refused.
		for _, reader := range []io.Reader{strings.NewReader(body), io.MultiReader(strings.NewReader(body))} {
			req := httptest.NewRequest(http.MethodPost, "/query", reader)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
		}
	}

	// A request under the cap still works.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/query", bytes.NewReader([]byte(`{"query":"{ __typename }"}`)))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "__typename")
}

func countTokens(t *testing.T, q string) int {
	t.Helper()
	lex := lexer.New(&ast.Source{Input: q})
	n := 0
	for {
		tok, err := lex.ReadToken()
		require.NoError(t, err)
		if tok.Kind == lexer.EOF {
			return n
		}
		n++
	}
}

// Every generated MCP tool query must pass the parser token limit with room
// to spare.
func TestQueryLimits_RealQueriesPass(t *testing.T) {
	require.NotEmpty(t, graph.MCPTools)
	for _, tool := range graph.MCPTools {
		require.Less(t, countTokens(t, tool.Query), maxQueryTokens, tool.Name)

		rec := postQuery(t, limitsServer(), tool.Query)
		require.NotContains(t, rec.Body.String(), "exceeded token limit", tool.Name)
		_, err := limitsExecutor().Execute(context.Background(), tool.Query, nil)
		if err != nil {
			require.NotContains(t, err.Error(), "exceeded token limit", tool.Name)
		}
	}
}

// A query that trips two different rules (FieldsOnCorrectType via unknown
// fields, KnownArgumentNames via unknown arguments) is capped in total, not per
// rule, and the counter does not carry over between validations.
func TestQueryLimits_ValidationErrorCapIsTotal(t *testing.T) {
	var b strings.Builder
	b.WriteString("{")
	for i := range 100 {
		fmt.Fprintf(&b, " nope%d", i)
	}
	for i := range 100 {
		fmt.Fprintf(&b, " __typename%d: __typename(bogus: %d)", i, i)
	}
	b.WriteString(" }")

	for range 2 {
		rec := postQuery(t, limitsServer(), b.String())
		var resp struct {
			Errors []struct {
				Message string
				Rule    string
			}
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.Len(t, resp.Errors, maxValidationErrors+1)
		require.Equal(t, "too many validation errors; only the first 20 are reported", resp.Errors[maxValidationErrors].Message)
	}
}
