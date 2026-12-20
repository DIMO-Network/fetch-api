package eventrepo_test

import (
	"context"
	"testing"

	"github.com/DIMO-Network/cloudevent"
	"github.com/DIMO-Network/fetch-api/pkg/eventrepo"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func parquetIdx(key string) cloudevent.CloudEvent[eventrepo.ObjectInfo] {
	return cloudevent.CloudEvent[eventrepo.ObjectInfo]{Data: eventrepo.ObjectInfo{Key: key}}
}

// A parquet index_key naming a bucket outside the allowlist must be refused
// before any S3 read: the mock fails the test on any call.
func TestParquetRefBucketNotAllowed(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)
	svc := eventrepo.New(nil, NewMockObjectGetter(ctrl), nil, "parquet-bucket", "blob-bucket")
	svc.AllowBuckets("cloudevent-bucket")

	for _, key := range []string{
		"s3://some-other-bucket/secret.parquet#0",
		"s3://blob-bucket/file.parquet#3", // blob bucket is presign-only, not a parquet source
	} {
		_, err := svc.ListCloudEventsFromIndexes(context.Background(), []cloudevent.CloudEvent[eventrepo.ObjectInfo]{parquetIdx(key)}, "cloudevent-bucket")
		require.ErrorIs(t, err, eventrepo.ErrBucketNotAllowed, key)

		idx := parquetIdx(key)
		_, err = svc.GetCloudEventFromIndex(context.Background(), &idx, "cloudevent-bucket")
		require.ErrorIs(t, err, eventrepo.ErrBucketNotAllowed, key)
	}
}
