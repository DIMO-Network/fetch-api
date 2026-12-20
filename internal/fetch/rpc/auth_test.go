package rpc

import (
	"context"
	"errors"
	"testing"

	"github.com/DIMO-Network/cloudevent"
	"github.com/DIMO-Network/fetch-api/pkg/eventrepo"
	"github.com/DIMO-Network/fetch-api/pkg/grpc"
	"github.com/DIMO-Network/token-exchange-api/pkg/tokenclaims"
	"github.com/rs/zerolog"
	ggrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

const (
	vehicleDID      = "did:erc721:137:0xbA5738a18d83D41847dfFbDC6101d37C69c9B0cF:42"
	vehicleDIDLower = "did:erc721:137:0xba5738a18d83d41847dffbdc6101d37c69c9b0cf:42"
	otherDID        = "did:erc721:137:0xbA5738a18d83D41847dfFbDC6101d37C69c9B0cF:43"
	storageNode     = "0x49eAf63eD94FEf3d40692862Eee2C8dB416B1a5f"
)

func in(v ...string) *grpc.StringFilterOption { return &grpc.StringFilterOption{In: v} }

func token(asset string, perms ...string) *tokenclaims.Token {
	return &tokenclaims.Token{CustomClaims: tokenclaims.CustomClaims{Asset: asset, Permissions: perms}}
}

func TestAuthorizeSearch(t *testing.T) {
	vinTok := token(vehicleDID, tokenclaims.PermissionGetVINCredential)
	rawTok := token(vehicleDID, tokenclaims.PermissionGetRawData)
	histTok := token(vehicleDID, tokenclaims.PermissionGetLocationHistory, tokenclaims.PermissionGetNonLocationHistory)
	locOnly := token(vehicleDID, tokenclaims.PermissionGetLocationHistory)
	ceTok := token(vehicleDID)
	ceTok.CloudEvents = &tokenclaims.CloudEvents{Events: []tokenclaims.Event{
		{EventType: cloudevent.TypeAttestation, Source: storageNode, IDs: []string{tokenclaims.GlobalIdentifier}},
	}}
	ceGlobal := token(vehicleDID)
	ceGlobal.CloudEvents = &tokenclaims.CloudEvents{Events: []tokenclaims.Event{
		{EventType: tokenclaims.GlobalIdentifier, Source: tokenclaims.GlobalIdentifier, IDs: []string{tokenclaims.GlobalIdentifier}},
	}}

	vinVC := &grpc.AdvancedSearchOptions{
		Subject: in(vehicleDID), Type: in(cloudevent.TypeAttestation),
		DataVersion: in(vinDataVersion), Source: in(storageNode),
	}
	fingerprint := eventrepoBasic(&grpc.SearchOptions{
		Subject: wrapperspb.String(vehicleDID), Type: wrapperspb.String(cloudevent.TypeFingerprint),
		Producer: wrapperspb.String("did:erc721:137:0x9c94C395cBcBDe662235E0A9d3bB87Ad708561BA:7"),
	})

	tests := []struct {
		name string
		tok  *tokenclaims.Token
		opts *grpc.AdvancedSearchOptions
		ok   bool
	}{
		{"VIN VC with GetVINCredential (telemetry vinVCLatest)", vinTok, vinVC, true},
		{"fingerprint with GetVINCredential (attestation-api)", vinTok, fingerprint, true},
		{"asset in other address case", token(vehicleDIDLower, tokenclaims.PermissionGetVINCredential), vinVC, true},
		{"VIN VC for another vehicle", vinTok, withSubject(vinVC, in(otherDID)), false},
		{"two subjects", vinTok, withSubject(vinVC, in(vehicleDID, otherDID)), false},
		{"subject with not_in", vinTok, withSubject(vinVC, &grpc.StringFilterOption{In: []string{vehicleDID}, NotIn: []string{"x"}}), false},
		{"subject with or", vinTok, withSubject(vinVC, &grpc.StringFilterOption{In: []string{vehicleDID}, Or: []*grpc.StringFilterOption{in(otherDID)}}), false},
		{"no subject", vinTok, &grpc.AdvancedSearchOptions{Type: in(cloudevent.TypeAttestation), DataVersion: in(vinDataVersion)}, false},
		{"nil options", vinTok, nil, false},
		{"token without asset", token("", tokenclaims.PermissionGetRawData), vinVC, false},
		{"attestation without VIN data version, VIN token", vinTok, &grpc.AdvancedSearchOptions{Subject: in(vehicleDID), Type: in(cloudevent.TypeAttestation)}, false},
		{"VIN token reading status", vinTok, &grpc.AdvancedSearchOptions{Subject: in(vehicleDID), Type: in(cloudevent.TypeStatus)}, false},
		{"VIN token with no type filter", vinTok, &grpc.AdvancedSearchOptions{Subject: in(vehicleDID)}, false},
		{"VIN token, type not_in", vinTok, &grpc.AdvancedSearchOptions{Subject: in(vehicleDID), Type: &grpc.StringFilterOption{NotIn: []string{cloudevent.TypeStatus}}}, false},
		{"VIN token, attestation plus status", vinTok, &grpc.AdvancedSearchOptions{Subject: in(vehicleDID), Type: in(cloudevent.TypeFingerprint, cloudevent.TypeStatus)}, false},
		{"raw data reads anything of its vehicle", rawTok, &grpc.AdvancedSearchOptions{Subject: in(vehicleDID)}, true},
		{"raw data, other vehicle", rawTok, &grpc.AdvancedSearchOptions{Subject: in(otherDID)}, false},
		{"full history reads anything", histTok, &grpc.AdvancedSearchOptions{Subject: in(vehicleDID), Type: in(cloudevent.TypeStatus)}, true},
		{"location history alone", locOnly, &grpc.AdvancedSearchOptions{Subject: in(vehicleDID), Type: in(cloudevent.TypeStatus)}, false},
		{"attestations by cloud_events grant, source pinned", ceTok, &grpc.AdvancedSearchOptions{Subject: in(vehicleDID), Type: in(cloudevent.TypeAttestation), Source: in(storageNode)}, true},
		{"attestations by grant, any source", ceTok, &grpc.AdvancedSearchOptions{Subject: in(vehicleDID), Type: in(cloudevent.TypeAttestation)}, false},
		{"attestations by grant, other source", ceTok, &grpc.AdvancedSearchOptions{Subject: in(vehicleDID), Type: in(cloudevent.TypeAttestation), Source: in("0x0000000000000000000000000000000000000001")}, false},
		{"attestations by global grant", ceGlobal, &grpc.AdvancedSearchOptions{Subject: in(vehicleDID), Type: in(cloudevent.TypeAttestation)}, true},
		{"global grant does not give fingerprint", ceGlobal, fingerprint, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := authorizeSearch(tt.tok, tt.opts)
			if (err == nil) != tt.ok {
				t.Fatalf("authorizeSearch() err = %v, want ok=%v", err, tt.ok)
			}
		})
	}
}

func eventrepoBasic(o *grpc.SearchOptions) *grpc.AdvancedSearchOptions { return searchOptions(o, nil) }

func withSubject(o *grpc.AdvancedSearchOptions, s *grpc.StringFilterOption) *grpc.AdvancedSearchOptions {
	c := proto.Clone(o).(*grpc.AdvancedSearchOptions)
	c.Subject = s
	return c
}

func TestAuthorizeRequestFromIndex(t *testing.T) {
	tok := token(vehicleDID, tokenclaims.PermissionGetVINCredential)
	req := func(subjects ...string) *grpc.ListCloudEventsFromKeysRequest {
		r := &grpc.ListCloudEventsFromKeysRequest{}
		for _, s := range subjects {
			r.Indexes = append(r.Indexes, &grpc.CloudEventIndex{
				Header: &grpc.CloudEventHeader{Subject: s},
				Data:   &grpc.ObjectInfo{Key: "k"},
			})
		}
		return r
	}
	if err := authorizeRequest(tok, req(vehicleDID, vehicleDIDLower)); err != nil {
		t.Fatalf("own subject refused: %v", err)
	}
	if err := authorizeRequest(tok, req(vehicleDID, otherDID)); err == nil {
		t.Fatal("other subject allowed")
	}
	if err := authorizeRequest(tok, &grpc.GetDefinitionRequest{}); err == nil {
		t.Fatal("unknown request type allowed")
	}
}

type fakeValidator struct {
	tok *tokenclaims.Token
	err error
}

func (f fakeValidator) ValidateToken(context.Context, string) (any, error) { return f.tok, f.err }

func fakeClaims(v any) (*tokenclaims.Token, bool) {
	t, ok := v.(*tokenclaims.Token)
	return t, ok && t != nil
}

func TestUnaryInterceptor(t *testing.T) {
	nop := zerolog.Nop()
	vinReq := &grpc.GetLatestCloudEventRequest{AdvancedOptions: &grpc.AdvancedSearchOptions{
		Subject: in(vehicleDID), Type: in(cloudevent.TypeAttestation), DataVersion: in(vinDataVersion),
	}}
	otherReq := &grpc.GetLatestCloudEventRequest{Options: &grpc.SearchOptions{
		Subject: wrapperspb.String(otherDID), Type: wrapperspb.String(cloudevent.TypeAttestation),
	}}
	withToken := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer abc"))
	noToken := context.Background()
	goodTok := fakeValidator{tok: token(vehicleDID, tokenclaims.PermissionGetVINCredential)}
	badTok := fakeValidator{err: errors.New("bad signature")}
	info := &ggrpc.UnaryServerInfo{FullMethod: grpc.FetchService_GetLatestCloudEvent_FullMethodName}
	defInfo := &ggrpc.UnaryServerInfo{FullMethod: grpc.FetchService_GetDefinition_FullMethodName}

	tests := []struct {
		name    string
		require bool
		v       fakeValidator
		ctx     context.Context
		info    *ggrpc.UnaryServerInfo
		req     any
		want    codes.Code
		ran     bool
	}{
		{"enforce: valid token, own vehicle", true, goodTok, withToken, info, vinReq, codes.OK, true},
		{"enforce: missing token", true, goodTok, noToken, info, vinReq, codes.Unauthenticated, false},
		{"enforce: invalid token", true, badTok, withToken, info, vinReq, codes.Unauthenticated, false},
		{"enforce: other vehicle", true, goodTok, withToken, info, otherReq, codes.PermissionDenied, false},
		{"enforce: GetDefinition needs no token", true, goodTok, noToken, defInfo, &grpc.GetDefinitionRequest{}, codes.OK, true},
		{"log: missing token runs", false, goodTok, noToken, info, vinReq, codes.OK, true},
		{"log: invalid token runs", false, badTok, withToken, info, vinReq, codes.OK, true},
		{"log: other vehicle runs", false, goodTok, withToken, info, otherReq, codes.OK, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := NewAuthorizer(tt.v, fakeClaims, tt.require, &nop)
			ran := false
			_, err := a.UnaryInterceptor()(tt.ctx, tt.req, tt.info, func(context.Context, any) (any, error) {
				ran = true
				return nil, nil
			})
			if c := status.Code(err); c != tt.want {
				t.Fatalf("code %v, want %v (%v)", c, tt.want, err)
			}
			if ran != tt.ran {
				t.Fatalf("handler ran = %v, want %v", ran, tt.ran)
			}
		})
	}
}

func TestCheckIndexRows(t *testing.T) {
	nop := zerolog.Nop()
	tok := token(vehicleDID, tokenclaims.PermissionGetVINCredential)
	ctx := context.WithValue(context.Background(), tokenCtxKey{}, tok)
	rows := indexRows(cloudevent.CloudEventHeader{Subject: vehicleDID, Type: cloudevent.TypeFingerprint})
	statusRows := indexRows(cloudevent.CloudEventHeader{Subject: vehicleDID, Type: cloudevent.TypeStatus})

	enforce := NewAuthorizer(fakeValidator{}, fakeClaims, true, &nop)
	if err := enforce.checkIndexRows(ctx, rows); err != nil {
		t.Fatalf("fingerprint row refused: %v", err)
	}
	if err := enforce.checkIndexRows(ctx, statusRows); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("status row: %v, want PermissionDenied", err)
	}
	if err := enforce.checkIndexRows(context.Background(), statusRows); err != nil {
		t.Fatalf("no token in ctx (log-mode pass-through) should not be checked: %v", err)
	}
	logMode := NewAuthorizer(fakeValidator{}, fakeClaims, false, &nop)
	if err := logMode.checkIndexRows(ctx, statusRows); err != nil {
		t.Fatalf("log mode refused: %v", err)
	}
}

func indexRows(h cloudevent.CloudEventHeader) []cloudevent.CloudEvent[eventrepo.ObjectInfo] {
	return []cloudevent.CloudEvent[eventrepo.ObjectInfo]{{CloudEventHeader: h, Data: eventrepo.ObjectInfo{Key: "k"}}}
}

func TestBearerAndCaller(t *testing.T) {
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(
		"authorization", "bearer  abc ",
		"l5d-client-id", "telemetry-api-prod.prod.serviceaccount.identity.linkerd.cluster.local",
	))
	if got := bearerFromMetadata(ctx); got != "abc" {
		t.Fatalf("bearer = %q", got)
	}
	if got := callerName(ctx); got != "telemetry-api-prod" {
		t.Fatalf("caller = %q", got)
	}
	spoofed := metadata.NewIncomingContext(context.Background(), metadata.Pairs("l5d-client-id", "random-1234.x"))
	if got := callerName(spoofed); got != "other" {
		t.Fatalf("caller = %q, want other", got)
	}
	if got := callerName(context.Background()); got != "unknown" {
		t.Fatalf("caller = %q", got)
	}
}
