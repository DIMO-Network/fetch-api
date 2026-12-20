package rpc

import (
	"context"
	"errors"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/DIMO-Network/cloudevent"
	"github.com/DIMO-Network/fetch-api/pkg/eventrepo"
	"github.com/DIMO-Network/fetch-api/pkg/grpc"
	"github.com/DIMO-Network/token-exchange-api/pkg/tokenclaims"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/rs/zerolog"
	ggrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// vinDataVersion is the data version of VIN credential attestations. A token
// with GetVINCredential may read dimo.attestation events pinned to it.
const vinDataVersion = "vin/v1.0"

// Auth results, the result label of fetch_grpc_auth_total.
const (
	resultOK      = "ok"
	resultExempt  = "exempt"
	resultMissing = "missing"
	resultInvalid = "invalid"
	resultDenied  = "denied"
)

var authTotal = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "fetch_grpc_auth_total",
	Help: "gRPC calls by method, caller and auth result (ok, exempt, missing, invalid, denied). In log mode missing/invalid/denied calls still run.",
}, []string{"method", "caller", "result"})

var errDenied = errors.New("token does not grant this request")

// TokenValidator validates a raw JWT. *validator.Validator implements it.
type TokenValidator interface {
	ValidateToken(ctx context.Context, token string) (any, error)
}

// ClaimsExtractor returns the token-exchange claims of a validated token.
type ClaimsExtractor func(validated any) (*tokenclaims.Token, bool)

type tokenCtxKey struct{}

// Authorizer checks the caller's forwarded token-exchange JWT on every RPC
// except GetDefinition, and checks that each request stays inside what the
// token grants: the subject must be the token's asset, and the token must hold
// the privilege for every event type the request can return.
//
// With require false (log mode) a missing, invalid or insufficient token is
// counted and logged, and the call still runs. With require true it is refused.
type Authorizer struct {
	validator TokenValidator
	claims    ClaimsExtractor
	require   bool
	log       zerolog.Logger
}

// NewAuthorizer creates an Authorizer.
func NewAuthorizer(v TokenValidator, claims ClaimsExtractor, require bool, log *zerolog.Logger) *Authorizer {
	l := log.With().Str("component", "grpc-auth").Logger().
		Sample(&zerolog.BurstSampler{Burst: 5, Period: time.Second})
	if !require {
		log.Warn().Msg("fetch gRPC JWT auth is in log mode (FETCH_GRPC_REQUIRE_JWT=false): missing, invalid and insufficient tokens are counted and logged, not refused")
	}
	return &Authorizer{validator: v, claims: claims, require: require, log: l}
}

// UnaryInterceptor validates the bearer token and authorizes the request.
func (a *Authorizer) UnaryInterceptor() ggrpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *ggrpc.UnaryServerInfo, handler ggrpc.UnaryHandler) (any, error) {
		method := path.Base(info.FullMethod)
		caller := callerName(ctx)
		if info.FullMethod == grpc.FetchService_GetDefinition_FullMethodName {
			authTotal.WithLabelValues(method, caller, resultExempt).Inc()
			return handler(ctx, req)
		}

		raw := bearerFromMetadata(ctx)
		if raw == "" {
			if err := a.reject(method, caller, resultMissing, status.Error(codes.Unauthenticated, "missing bearer token"), nil); err != nil {
				return nil, err
			}
			return handler(ctx, req)
		}

		validated, err := a.validator.ValidateToken(ctx, raw)
		if err != nil {
			if err := a.reject(method, caller, resultInvalid, status.Error(codes.Unauthenticated, "invalid token"), err); err != nil {
				return nil, err
			}
			return handler(ctx, req)
		}
		tok, ok := a.claims(validated)
		if !ok {
			if err := a.reject(method, caller, resultInvalid, status.Error(codes.Unauthenticated, "invalid token claims"), nil); err != nil {
				return nil, err
			}
			return handler(ctx, req)
		}

		ctx = context.WithValue(ctx, tokenCtxKey{}, tok)
		if err := authorizeRequest(tok, req); err != nil {
			if err := a.reject(method, caller, resultDenied, status.Error(codes.PermissionDenied, err.Error()), err); err != nil {
				return nil, err
			}
			return handler(ctx, req)
		}
		authTotal.WithLabelValues(method, caller, resultOK).Inc()
		return handler(ctx, req)
	}
}

// checkIndexRows authorizes index rows looked up for ListCloudEventsFromIndex.
// It returns nil when there is no token in ctx (log mode lets those through)
// or when the token grants every row.
func (a *Authorizer) checkIndexRows(ctx context.Context, rows []cloudevent.CloudEvent[eventrepo.ObjectInfo]) error {
	tok, _ := ctx.Value(tokenCtxKey{}).(*tokenclaims.Token)
	if tok == nil {
		return nil
	}
	for i := range rows {
		if err := authorizeSearch(tok, headerOptions(&rows[i].CloudEventHeader)); err != nil {
			method := path.Base(grpc.FetchService_ListCloudEventsFromIndex_FullMethodName)
			return a.reject(method, callerName(ctx), resultDenied, status.Error(codes.PermissionDenied, err.Error()), err)
		}
	}
	return nil
}

// reject counts and logs a failed check. It returns the error to send in
// enforce mode, nil in log mode.
func (a *Authorizer) reject(method, caller, result string, st error, cause error) error {
	authTotal.WithLabelValues(method, caller, result).Inc()
	if result != resultMissing {
		a.log.Warn().Err(cause).Str("method", method).Str("caller", caller).Str("result", result).
			Bool("enforced", a.require).Msg("fetch gRPC auth check failed")
	}
	if a.require {
		return st
	}
	return nil
}

// authorizeRequest checks a request against the token. ListCloudEventsFromIndex
// is checked here on the subjects its caller names, then again on the stored
// index rows (checkIndexRows), since only those say what will be read.
func authorizeRequest(tok *tokenclaims.Token, req any) error {
	switch r := req.(type) {
	case *grpc.GetLatestIndexRequest:
		return authorizeSearch(tok, searchOptions(r.GetOptions(), r.GetAdvancedOptions()))
	case *grpc.ListIndexesRequest:
		return authorizeSearch(tok, searchOptions(r.GetOptions(), r.GetAdvancedOptions()))
	case *grpc.GetLatestCloudEventRequest:
		return authorizeSearch(tok, searchOptions(r.GetOptions(), r.GetAdvancedOptions()))
	case *grpc.ListCloudEventsRequest:
		return authorizeSearch(tok, searchOptions(r.GetOptions(), r.GetAdvancedOptions()))
	case *grpc.ListCloudEventsFromKeysRequest:
		for _, idx := range r.GetIndexes() {
			if !sameSubject(idx.GetHeader().GetSubject(), tok.Asset) {
				return errors.New("index subject is not the token's asset")
			}
		}
		return nil
	default:
		return errors.New("unknown request type")
	}
}

// searchOptions returns the filter the server will run: the advanced options
// when set (the RPCs ignore the basic ones then), else the basic ones converted.
func searchOptions(basic *grpc.SearchOptions, advanced *grpc.AdvancedSearchOptions) *grpc.AdvancedSearchOptions {
	if advanced != nil {
		return advanced
	}
	return eventrepo.ConvertSearchOptionsToAdvanced(basic)
}

// headerOptions describes one stored event as the filter that matches it.
func headerOptions(h *cloudevent.CloudEventHeader) *grpc.AdvancedSearchOptions {
	in := func(v string) *grpc.StringFilterOption { return &grpc.StringFilterOption{In: []string{v}} }
	return &grpc.AdvancedSearchOptions{
		Subject:     in(h.Subject),
		Type:        in(h.Type),
		DataVersion: in(h.DataVersion),
		Source:      in(h.Source),
		Id:          in(h.ID),
	}
}

// authorizeSearch checks that every event opts can match is granted by tok.
//
//   - The subject filter must be exactly the token's asset.
//   - GetRawData, or both GetLocationHistory and GetNonLocationHistory, grant
//     every event type (the HTTP API's rule).
//   - Otherwise the type filter must list the types, and each must be granted:
//     dimo.fingerprint by GetVINCredential; dimo.attestation by
//     GetVINCredential when the data version is pinned to the VIN credential's,
//     or else by a cloud_events grant covering the source and id filters.
func authorizeSearch(tok *tokenclaims.Token, opts *grpc.AdvancedSearchOptions) error {
	if tok.Asset == "" {
		return errors.New("token has no asset")
	}
	subjects, ok := exactValues(opts.GetSubject())
	if !ok || len(subjects) != 1 || !sameSubject(subjects[0], tok.Asset) {
		return errors.New("subject filter must be exactly the token's asset")
	}
	if slices.Contains(tok.Permissions, tokenclaims.PermissionGetRawData) ||
		(slices.Contains(tok.Permissions, tokenclaims.PermissionGetLocationHistory) &&
			slices.Contains(tok.Permissions, tokenclaims.PermissionGetNonLocationHistory)) {
		return nil
	}
	types, ok := exactValues(opts.GetType())
	if !ok {
		return errors.New("type filter must list the event types")
	}
	hasVIN := slices.Contains(tok.Permissions, tokenclaims.PermissionGetVINCredential)
	for _, typ := range types {
		switch typ {
		case cloudevent.TypeFingerprint:
			if !hasVIN {
				return errDenied
			}
		case cloudevent.TypeAttestation:
			if hasVIN && pinnedTo(opts.GetDataVersion(), vinDataVersion) {
				continue
			}
			if !cloudEventsGranted(tok, typ, opts.GetSource(), opts.GetId()) {
				return errDenied
			}
		default:
			return errDenied
		}
	}
	return nil
}

// cloudEventsGranted reports whether the token's cloud_events grant covers
// events of typ for every source and id the filters allow. An unset filter
// means any value, which only a "*" grant covers.
func cloudEventsGranted(tok *tokenclaims.Token, typ string, sourceFilter, idFilter *grpc.StringFilterOption) bool {
	if tok.CloudEvents == nil {
		return false
	}
	sources := []string{tokenclaims.GlobalIdentifier}
	if sourceFilter != nil {
		var ok bool
		if sources, ok = exactValues(sourceFilter); !ok {
			return false
		}
	}
	ids := []string{tokenclaims.GlobalIdentifier}
	if idFilter != nil {
		var ok bool
		if ids, ok = exactValues(idFilter); !ok {
			return false
		}
	}
	for _, source := range sources {
		for _, id := range ids {
			if !grantCovers(tok.CloudEvents.Events, typ, source, id) {
				return false
			}
		}
	}
	return true
}

func grantCovers(events []tokenclaims.Event, typ, source, id string) bool {
	for _, ce := range events {
		if ce.EventType != typ && ce.EventType != tokenclaims.GlobalIdentifier {
			continue
		}
		if !strings.EqualFold(ce.Source, source) && ce.Source != tokenclaims.GlobalIdentifier {
			continue
		}
		if slices.Contains(ce.IDs, id) || slices.Contains(ce.IDs, tokenclaims.GlobalIdentifier) {
			return true
		}
	}
	return false
}

// exactValues returns the values of a filter that is a plain non-empty In list
// (no NotIn, no Or), so the set of values it can match is known.
func exactValues(f *grpc.StringFilterOption) ([]string, bool) {
	if f == nil || len(f.GetIn()) == 0 || len(f.GetNotIn()) != 0 || len(f.GetOr()) != 0 {
		return nil, false
	}
	return f.GetIn(), true
}

// pinnedTo reports whether the filter matches exactly one value, want.
func pinnedTo(f *grpc.StringFilterOption, want string) bool {
	vals, ok := exactValues(f)
	return ok && len(vals) == 1 && vals[0] == want
}

// sameSubject compares two subjects, as ERC-721 DIDs when both parse (so the
// contract address case does not matter), else as strings.
func sameSubject(a, b string) bool {
	if a == b {
		return a != ""
	}
	da, errA := cloudevent.DecodeERC721DID(a)
	db, errB := cloudevent.DecodeERC721DID(b)
	if errA != nil || errB != nil || da.TokenID == nil || db.TokenID == nil {
		return false
	}
	return da.ChainID == db.ChainID && da.ContractAddress == db.ContractAddress && da.TokenID.Cmp(db.TokenID) == 0
}

// bearerFromMetadata returns the token in the authorization metadata, with or
// without a Bearer scheme; empty when absent.
func bearerFromMetadata(ctx context.Context) string {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return ""
	}
	vals := md.Get("authorization")
	if len(vals) == 0 {
		return ""
	}
	tok := strings.TrimSpace(vals[0])
	const scheme = "bearer "
	if len(tok) >= len(scheme) && strings.EqualFold(tok[:len(scheme)], scheme) {
		return strings.TrimSpace(tok[len(scheme):])
	}
	return tok
}

// knownCallers are the ServiceAccount names (env suffix stripped) reported as
// themselves in the caller label; any other value becomes "other", so a client
// that sets the header cannot grow the metric's label set.
var knownCallers = map[string]bool{"identity-api": true, "telemetry-api": true, "attestation-api": true}

// callerName returns the caller ServiceAccount from the Linkerd client identity
// header, bounded to knownCallers ("other" / "unknown" otherwise). It labels
// metrics and logs only and is never used for decisions.
func callerName(ctx context.Context) string {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return "unknown"
	}
	vals := md.Get("l5d-client-id")
	if len(vals) == 0 || vals[0] == "" {
		return "unknown"
	}
	name, _, _ := strings.Cut(vals[0], ".")
	base := strings.TrimSuffix(strings.TrimSuffix(name, "-prod"), "-dev")
	if !knownCallers[base] {
		return "other"
	}
	return name
}
