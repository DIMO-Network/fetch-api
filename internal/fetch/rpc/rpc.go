// Package rpc provides the gRPC server implementation for the index repo service.
package rpc

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/DIMO-Network/cloudevent"
	"github.com/DIMO-Network/fetch-api/internal/fetch"
	"github.com/DIMO-Network/fetch-api/pkg/eventrepo"
	"github.com/DIMO-Network/fetch-api/pkg/grpc"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// Server is used to implement grpc.IndexRepoServiceServer.
type Server struct {
	eventService *eventrepo.Service
	grpc.UnimplementedFetchServiceServer
	buckets []string
	auth    *Authorizer
}

// NewServer creates a new Server instance. auth checks the index rows that
// ListCloudEventsFromIndex reads; its interceptor must be installed on the
// gRPC server too.
func NewServer(buckets []string, eventService *eventrepo.Service, auth *Authorizer) *Server {
	return &Server{
		eventService: eventService,
		buckets:      buckets,
		auth:         auth,
	}
}

// GetLatestIndex translates the gRPC call to the indexrepo type and returns the latest index for the given options.
func (s *Server) GetLatestIndex(ctx context.Context, req *grpc.GetLatestIndexRequest) (*grpc.GetLatestIndexResponse, error) {
	var index cloudevent.CloudEvent[eventrepo.ObjectInfo]
	var err error

	if req.GetAdvancedOptions() != nil {
		// gRPC callers see no tombstone suppression by default; the GraphQL
		// includeDeleted flag is the public surface for opting in.
		index, err = s.eventService.GetLatestIndexAdvanced(ctx, req.GetAdvancedOptions(), true)
	} else {
		index, err = s.eventService.GetLatestIndex(ctx, req.GetOptions())
	}

	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, status.Error(codes.NotFound, "no index key Found")
		}
		return nil, status.Errorf(codes.Internal, "failed to get latest index: %v", err)
	}
	return &grpc.GetLatestIndexResponse{
		Index: &grpc.CloudEventIndex{
			Data: &grpc.ObjectInfo{
				Key: index.Data.Key,
			},
			Header: grpc.CloudEventHeaderToProto(&index.CloudEventHeader),
		},
	}, nil
}

// ListIndexes translates the gRPC call to the indexrepo type and fetches index keys for the given options.
func (s *Server) ListIndexes(ctx context.Context, req *grpc.ListIndexesRequest) (*grpc.ListIndexesResponse, error) {
	var indexObjs []cloudevent.CloudEvent[eventrepo.ObjectInfo]
	var err error

	if req.GetAdvancedOptions() != nil {
		indexObjs, err = s.eventService.ListIndexesAdvanced(ctx, int(req.GetLimit()), req.GetAdvancedOptions(), true)
	} else {
		indexObjs, err = s.eventService.ListIndexes(ctx, int(req.GetLimit()), req.GetOptions())
	}

	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, status.Error(codes.NotFound, "no index key Found")
		}
		return nil, status.Errorf(codes.Internal, "failed to get index keys: %v", err)
	}
	indexList := make([]*grpc.CloudEventIndex, len(indexObjs))
	for i := range indexObjs {
		indexList[i] = &grpc.CloudEventIndex{
			Data: &grpc.ObjectInfo{
				Key: indexObjs[i].Data.Key,
			},
			Header: grpc.CloudEventHeaderToProto(&indexObjs[i].CloudEventHeader),
		}
	}
	return &grpc.ListIndexesResponse{Indexes: indexList}, nil
}

// ListCloudEvents translates the gRPC call to the indexrepo type and fetches data for the given options.
func (s *Server) ListCloudEvents(ctx context.Context, req *grpc.ListCloudEventsRequest) (*grpc.ListCloudEventsResponse, error) {
	var metaList []cloudevent.CloudEvent[eventrepo.ObjectInfo]
	var err error

	if req.GetAdvancedOptions() != nil {
		metaList, err = s.eventService.ListIndexesAdvanced(ctx, int(req.GetLimit()), req.GetAdvancedOptions(), true)
	} else {
		metaList, err = s.eventService.ListIndexes(ctx, int(req.GetLimit()), req.GetOptions())
	}

	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, status.Error(codes.NotFound, "no index keys Found")
		}
		return nil, status.Errorf(codes.Internal, "failed to get index keys: %v", err)
	}
	data, err := fetch.ListCloudEventsFromIndexes(ctx, s.eventService, metaList, s.buckets)
	if err != nil {
		return nil, objectError(err, "failed to get objects")
	}

	events := make([]*grpc.CloudEvent, len(data))
	for i, d := range data {
		events[i] = grpc.CloudEventToProto(d)
	}
	return &grpc.ListCloudEventsResponse{CloudEvents: events}, nil
}

// GetLatestCloudEvent translates the gRPC call to the indexrepo type and fetches the latest data for the given options.
func (s *Server) GetLatestCloudEvent(ctx context.Context, req *grpc.GetLatestCloudEventRequest) (*grpc.GetLatestCloudEventResponse, error) {
	var metadata cloudevent.CloudEvent[eventrepo.ObjectInfo]
	var err error

	if req.GetAdvancedOptions() != nil {
		metadata, err = s.eventService.GetLatestIndexAdvanced(ctx, req.GetAdvancedOptions(), true)
	} else {
		metadata, err = s.eventService.GetLatestIndex(ctx, req.GetOptions())
	}

	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, status.Error(codes.NotFound, "no index key Found")
		}
		return nil, status.Errorf(codes.Internal, "failed to get latest index: %v", err)
	}
	latestData, err := fetch.GetCloudEventFromIndex(ctx, s.eventService, &metadata, s.buckets)
	if err != nil {
		return nil, objectError(err, "failed to get latest object")
	}
	return &grpc.GetLatestCloudEventResponse{CloudEvent: grpc.CloudEventToProto(latestData)}, nil
}

// ListCloudEventsFromIndex returns the cloud events behind the given index keys.
// Only the subject and key of each index are taken from the caller: the rows
// are looked up in the index under that subject, and the stored header and
// object reference are used, so a caller cannot point the server at an object
// that is not indexed for the subject (or at another bucket). A key that is
// not indexed for its subject is NotFound.
func (s *Server) ListCloudEventsFromIndex(ctx context.Context, req *grpc.ListCloudEventsFromKeysRequest) (*grpc.ListCloudEventsFromKeysResponse, error) {
	protoIndexList := req.GetIndexes()
	if len(protoIndexList) > maxIndexKeys {
		return nil, status.Errorf(codes.InvalidArgument, "at most %d indexes per request", maxIndexKeys)
	}
	keysBySubject := map[string][]string{}
	for _, index := range protoIndexList {
		subject := index.GetHeader().GetSubject()
		key := index.GetData().GetKey()
		if subject == "" || key == "" {
			return nil, status.Error(codes.InvalidArgument, "every index needs a header subject and a key")
		}
		keysBySubject[subject] = append(keysBySubject[subject], key)
	}
	type subjectKey struct{ subject, key string }
	stored := make(map[subjectKey]cloudevent.CloudEvent[eventrepo.ObjectInfo], len(protoIndexList))
	for subject, keys := range keysBySubject {
		rows, err := s.eventService.ListIndexesForKeys(ctx, subject, keys)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to look up index keys: %v", err)
		}
		for _, row := range rows {
			stored[subjectKey{subject, row.Data.Key}] = row
		}
	}
	events := make([]cloudevent.CloudEvent[eventrepo.ObjectInfo], len(protoIndexList))
	for i, index := range protoIndexList {
		row, ok := stored[subjectKey{index.GetHeader().GetSubject(), index.GetData().GetKey()}]
		if !ok {
			return nil, status.Error(codes.NotFound, "index key not found for subject")
		}
		events[i] = row
	}
	if s.auth != nil {
		if err := s.auth.checkIndexRows(ctx, events); err != nil {
			return nil, err
		}
	}
	data, err := fetch.ListCloudEventsFromIndexes(ctx, s.eventService, events, s.buckets)
	if err != nil {
		return nil, objectError(err, "failed to get objects")
	}
	dataObjects := make([]*grpc.CloudEvent, len(data))
	for i, d := range data {
		dataObjects[i] = grpc.CloudEventToProto(d)
	}
	return &grpc.ListCloudEventsFromKeysResponse{CloudEvents: dataObjects}, nil
}

// maxIndexKeys caps ListCloudEventsFromIndex requests (the index query limit).
const maxIndexKeys = 1000

// deviceDefinitionType is the cloud event type of device definition documents.
const deviceDefinitionType = "dimo.document.devicedefinition"

type deviceDefinitionDoc struct {
	Data struct {
		DeviceDefinitionID string `json:"deviceDefinitionId"`
		Manufacturer       struct {
			Name string `json:"name"`
		} `json:"manufacturer"`
		Model string `json:"model"`
		Year  int32  `json:"year"`
	} `json:"data"`
}

// GetDefinition returns the device definition fields of the vehicle's latest
// dimo.document.devicedefinition document, NotFound when it has none. It needs
// no token, so it reads that one type and returns only these fields.
func (s *Server) GetDefinition(ctx context.Context, req *grpc.GetDefinitionRequest) (*grpc.GetDefinitionResponse, error) {
	subject := req.GetSubject()
	if _, err := cloudevent.DecodeERC721DID(subject); err != nil {
		return nil, status.Error(codes.InvalidArgument, "subject must be a vehicle DID")
	}
	index, err := s.eventService.GetLatestIndex(ctx, &grpc.SearchOptions{
		Subject: wrapperspb.String(subject),
		Type:    wrapperspb.String(deviceDefinitionType),
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, status.Error(codes.NotFound, "no device definition document")
		}
		return nil, status.Errorf(codes.Internal, "failed to get latest index: %v", err)
	}
	event, err := fetch.GetCloudEventFromIndex(ctx, s.eventService, &index, s.buckets)
	if err != nil {
		return nil, objectError(err, "failed to get device definition document")
	}
	if len(event.Data) == 0 {
		return nil, status.Error(codes.NotFound, "empty device definition document")
	}
	var doc deviceDefinitionDoc
	if err := json.Unmarshal(event.Data, &doc); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to decode device definition document: %v", err)
	}
	return &grpc.GetDefinitionResponse{
		DeviceDefinitionId: doc.Data.DeviceDefinitionID,
		Make:               doc.Data.Manufacturer.Name,
		Model:              doc.Data.Model,
		Year:               doc.Data.Year,
	}, nil
}

// objectError maps an error from fetching objects to a gRPC status. An index entry whose
// object is in no bucket (S3 NoSuchKey) is NotFound, the same as a missing index entry, so
// callers treat it as "no data" rather than a server fault. Anything else is Internal, and
// MaskInternalErrors replaces its message before it leaves the server.
func objectError(err error, msg string) error {
	var noSuchKey *types.NoSuchKey
	if errors.As(err, &noSuchKey) {
		return status.Error(codes.NotFound, msg)
	}
	return status.Errorf(codes.Internal, "%s: %v", msg, err)
}
