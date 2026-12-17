package rpc

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestMaskInternalErrors(t *testing.T) {
	s3Text := "operation error S3: GetObject, https response error StatusCode: 403, api error AccessDenied: dimo-storage-prod/secret-key"
	tests := []struct {
		name     string
		err      error
		wantCode codes.Code
		wantMsg  string
	}{
		{"internal with S3 text", status.Errorf(codes.Internal, "failed to get objects: %s", s3Text), codes.Internal, InternalErrorMessage},
		{"objectError other failure", objectError(errors.New(s3Text), "failed to get objects"), codes.Internal, InternalErrorMessage},
		{"unknown", status.Error(codes.Unknown, s3Text), codes.Unknown, InternalErrorMessage},
		{"panic recovery text", status.Errorf(codes.Internal, "runtime error: index out of range"), codes.Internal, InternalErrorMessage},
		{"plain error", errors.New(s3Text), codes.Internal, InternalErrorMessage},
		{"not found keeps its message", objectError(fmt.Errorf("wrap: %w", &types.NoSuchKey{}), "failed to get objects"), codes.NotFound, "failed to get objects"},
		{"invalid argument passes", status.Error(codes.InvalidArgument, "limit must be positive"), codes.InvalidArgument, "limit must be positive"},
		{"canceled", context.Canceled, codes.Canceled, context.Canceled.Error()},
		{"deadline", fmt.Errorf("query: %w", context.DeadlineExceeded), codes.DeadlineExceeded, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, got := MaskInternalErrors(context.Background(), nil, &grpc.UnaryServerInfo{},
				func(context.Context, any) (any, error) { return nil, tt.err })
			st := status.Convert(got)
			if st.Code() != tt.wantCode {
				t.Fatalf("code %v, want %v", st.Code(), tt.wantCode)
			}
			if tt.wantMsg != "" && st.Message() != tt.wantMsg {
				t.Fatalf("message %q, want %q", st.Message(), tt.wantMsg)
			}
			if strings.Contains(st.Message(), "dimo-storage-prod") {
				t.Fatalf("message leaks S3 text: %q", st.Message())
			}
		})
	}
}

func TestMaskInternalErrorsPassesSuccess(t *testing.T) {
	resp, err := MaskInternalErrors(context.Background(), nil, &grpc.UnaryServerInfo{},
		func(context.Context, any) (any, error) { return "ok", nil })
	if err != nil || resp != "ok" {
		t.Fatalf("got %v, %v", resp, err)
	}
}
