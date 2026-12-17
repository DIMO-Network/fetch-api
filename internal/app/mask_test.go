package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/DIMO-Network/cloudevent"
	"github.com/DIMO-Network/fetch-api/internal/graph"
	"github.com/DIMO-Network/fetch-api/pkg/eventrepo"
	"github.com/DIMO-Network/server-garage/pkg/gql/errorhandler"
	"github.com/DIMO-Network/token-exchange-api/pkg/tokenclaims"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// secretErrText looks like the S3/ClickHouse detail that must never reach a
// GraphQL caller.
const secretErrText = "operation error S3: GetObject, bucket dimo-ingest-cloudevent-prod, https://10.0.0.1: AccessDenied"

// secretFragments are the parts of secretErrText a response must not contain.
var secretFragments = []string{"operation error S3", "dimo-ingest-cloudevent-prod", "10.0.0.1", "AccessDenied"}

// failingConn is a ClickHouse connection whose queries fail with secretErrText.
type failingConn struct {
	driver.Conn
}

func (failingConn) Query(context.Context, string, ...any) (driver.Rows, error) {
	return nil, errors.New(secretErrText)
}

type gqlResponse struct {
	Errors []struct {
		Message    string         `json:"message"`
		Extensions map[string]any `json:"extensions"`
	} `json:"errors"`
}

// executeFunc runs one GraphQL query and returns the raw JSON response.
type executeFunc func(t *testing.T, ctx context.Context, query string) []byte

func TestGraphQLErrorMasking(t *testing.T) {
	subject := cloudevent.ERC721DID{
		ChainID:         137,
		ContractAddress: common.HexToAddress("0xbA5738a18d83D41847dfFbDC6101d37C69c9B0cF"),
		TokenID:         big.NewInt(22892),
	}.String()
	otherSubject := cloudevent.ERC721DID{
		ChainID:         137,
		ContractAddress: common.HexToAddress("0xbA5738a18d83D41847dfFbDC6101d37C69c9B0cF"),
		TokenID:         big.NewInt(1),
	}.String()

	es := newExecutableSchema(eventrepo.New(failingConn{}, nil, nil, "", ""), nil, nil)
	httpSrv := newGraphQLHandler(es)
	mcpExec := newMCPExecutor(es)

	entryPoints := map[string]executeFunc{
		"http": func(t *testing.T, ctx context.Context, query string) []byte {
			body, err := json.Marshal(map[string]any{"query": query})
			require.NoError(t, err)
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/query", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			httpSrv.ServeHTTP(rec, req)
			return rec.Body.Bytes()
		},
		"mcp": func(t *testing.T, ctx context.Context, query string) []byte {
			out, err := mcpExec.Execute(ctx, query, nil)
			require.NoError(t, err)
			return out
		},
	}

	query := `{ latestIndex(did: "` + subject + `") { header { id } } }`

	tests := []struct {
		name        string
		ctx         context.Context
		wantMessage string
		wantCode    string
	}{
		{
			name:        "raw resolver error is masked",
			ctx:         withToken(subject, tokenclaims.PermissionGetRawData),
			wantMessage: errorhandler.InternalErrorMessage,
			wantCode:    errorhandler.CodeInternalServerError,
		},
		{
			name:        "missing token claims",
			ctx:         context.Background(),
			wantMessage: "unauthorized: no token claims",
			wantCode:    errorhandler.CodeUnauthorized,
		},
		{
			name:        "missing permission",
			ctx:         withToken(subject),
			wantMessage: "unauthorized: token does not have required permission for this operation",
			wantCode:    errorhandler.CodeForbidden,
		},
		{
			name:        "no access to subject",
			ctx:         withToken(otherSubject, tokenclaims.PermissionGetRawData),
			wantMessage: "unauthorized: token does not have access to this subject",
			wantCode:    errorhandler.CodeForbidden,
		},
	}

	for epName, execute := range entryPoints {
		for _, tt := range tests {
			t.Run(epName+"/"+tt.name, func(t *testing.T) {
				raw := execute(t, tt.ctx, query)
				for _, secret := range secretFragments {
					assert.NotContains(t, string(raw), secret)
				}

				var resp gqlResponse
				require.NoError(t, json.Unmarshal(raw, &resp), string(raw))
				require.Len(t, resp.Errors, 1, string(raw))
				assert.Equal(t, tt.wantMessage, resp.Errors[0].Message)
				assert.Equal(t, tt.wantCode, resp.Errors[0].Extensions["code"])
			})
		}
	}
}

func withToken(asset string, permissions ...string) context.Context {
	return context.WithValue(context.Background(), graph.ClaimsContextKey{}, &tokenclaims.Token{
		CustomClaims: tokenclaims.CustomClaims{
			Asset:       asset,
			Permissions: permissions,
		},
	})
}
