package graph

//go:generate go run github.com/DIMO-Network/server-garage/cmd/mcpgen -schema ../../schema/ -prefix fetch -out mcp_tools_gen.go -package graph

import (
	"context"
	"errors"
	"slices"

	"github.com/DIMO-Network/cloudevent"
	"github.com/DIMO-Network/fetch-api/internal/graph/model"
	"github.com/DIMO-Network/fetch-api/internal/identity"
	"github.com/DIMO-Network/fetch-api/pkg/eventrepo"
	"github.com/DIMO-Network/fetch-api/pkg/grpc"
	"github.com/DIMO-Network/server-garage/pkg/gql/errorhandler"
	"github.com/DIMO-Network/token-exchange-api/pkg/tokenclaims"
)

// This file will not be regenerated automatically.
//
// It serves as dependency injection for your app, add any dependencies you require here.

// ClaimsContextKey is the context key for token claims (set by JWT middleware).
type ClaimsContextKey struct{}

type Resolver struct {
	EventService   *eventrepo.Service
	Buckets        []string
	IdentityClient identity.Client
}

// Caller-facing access errors. Resolvers return them coded (see callerError)
// so errorhandler.MaskRawErrors passes them through with their message; any
// other uncoded resolver error reaches the caller as "internal server error".
var (
	errNoTokenClaims     = errors.New("unauthorized: no token claims")
	errNoPermission      = errors.New("unauthorized: token does not have required permission for this operation")
	errNoAccessToSubject = errors.New("unauthorized: token does not have access to this subject")
)

// callerError codes err for the GraphQL caller, keeping its message. The
// sentinel stays in the gqlerror's Err, so errors.Is still matches it.
func callerError(ctx context.Context, err error, code string) error {
	return errorhandler.NewErrorWithMsg(ctx, err, err.Error(), code)
}

// requireSubjectOptsByDID validates raw-data access and returns advanced search options for the DID.
// requestedDID: the DID from the client (e.g. cloudEvents(did: "...")).
// tokenSubjectDID: the DID the JWT grants access to (tok.Asset).
func (r *queryResolver) requireSubjectOptsByDID(ctx context.Context, requestedDID string, filter *model.CloudEventFilter) (*grpc.AdvancedSearchOptions, error) {
	token, err := requireRawDataToken(ctx)
	if err != nil {
		return nil, err
	}
	tokenSubjectDID := token.Asset // DID the JWT permits access to
	searchSubject, err := r.ensureRequestedDIDLinkedToPermissionedSubject(ctx, requestedDID, tokenSubjectDID)
	if err != nil {
		return nil, err
	}
	return filterToAdvancedSearchOptions(filter, searchSubject), nil
}

// requireRawDataToken returns the token if the context has claims and the token has raw-data permission.
// Call this first so unauthenticated or insufficient-permission requests get a clear error before any DID resolution.
func requireRawDataToken(ctx context.Context) (*tokenclaims.Token, error) {
	tok, _ := ctx.Value(ClaimsContextKey{}).(*tokenclaims.Token)
	if tok == nil {
		return nil, callerError(ctx, errNoTokenClaims, errorhandler.CodeUnauthorized)
	}
	hasGetRawData := slices.Contains(tok.Permissions, tokenclaims.PermissionGetRawData)
	hasLocationHistory := slices.Contains(tok.Permissions, tokenclaims.PermissionGetLocationHistory)
	hasNonLocationHistory := slices.Contains(tok.Permissions, tokenclaims.PermissionGetNonLocationHistory)
	hasAllTimeData := hasLocationHistory && hasNonLocationHistory
	if !hasGetRawData && !hasAllTimeData {
		return nil, callerError(ctx, errNoPermission, errorhandler.CodeForbidden)
	}
	return tok, nil
}

// ensureRequestedDIDLinkedToPermissionedSubject verifies the client-requested DID is allowed by the token.
// requestedDID: the DID from the query (e.g. cloudEvents(did: "...")).
// tokenSubjectDID: the DID the JWT grants access to (tok.Asset).
func (r *queryResolver) ensureRequestedDIDLinkedToPermissionedSubject(ctx context.Context, requestedDID string, tokenSubjectDID string) (string, error) {
	// Direct match works for any DID format (did:ethr, did:erc721, etc.).
	if requestedDID == tokenSubjectDID {
		return requestedDID, nil
	}
	// Device-resolution path requires an ERC721 DID.
	requestedDIDParsed, err := cloudevent.DecodeERC721DID(requestedDID)
	if err != nil {
		return "", callerError(ctx, errNoAccessToSubject, errorhandler.CodeForbidden)
	}
	if r.IdentityClient == nil {
		return "", callerError(ctx, errNoAccessToSubject, errorhandler.CodeForbidden)
	}
	linkedDID, err := r.IdentityClient.GetLinkedDIDForDevice(ctx, requestedDIDParsed.String())
	if err != nil || linkedDID != tokenSubjectDID {
		return "", callerError(ctx, errNoAccessToSubject, errorhandler.CodeForbidden)
	}
	return requestedDIDParsed.String(), nil
}
