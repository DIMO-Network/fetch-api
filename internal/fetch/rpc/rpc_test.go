package rpc

import (
	"errors"
	"fmt"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestObjectError(t *testing.T) {
	missing := fmt.Errorf("object not found in any bucket: %w",
		fmt.Errorf("get object dimo-storage-prod/key: %w", &types.NoSuchKey{}))
	tests := []struct {
		name string
		err  error
		want codes.Code
	}{
		{"object in no bucket", missing, codes.NotFound},
		{"bare NoSuchKey", &types.NoSuchKey{}, codes.NotFound},
		{"other failure", errors.New("access denied"), codes.Internal},
		{"wrapped other failure", fmt.Errorf("failed to get object: %w", errors.New("timeout")), codes.Internal},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := objectError(tt.err, "failed to get latest object")
			if c := status.Code(got); c != tt.want {
				t.Fatalf("code %v, want %v (%v)", c, tt.want, got)
			}
		})
	}
}
