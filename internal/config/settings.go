// Package config holds application configuration settings.
package config

import (
	"fmt"

	"github.com/DIMO-Network/clickhouse-infra/pkg/connect/config"
	"github.com/DIMO-Network/fetch-api/internal/httpmw"
)

// Settings contains the application config.
type Settings struct {
	Port                      int             `yaml:"PORT"`
	MonPort                   int             `yaml:"MON_PORT"`
	GRPCPort                  int             `yaml:"GRPC_PORT"`
	EnablePprof               bool            `yaml:"ENABLE_PPROF"`
	MaxRequestDuration        string          `yaml:"MAX_REQUEST_DURATION"`
	TokenExchangeJWTKeySetURL string          `yaml:"TOKEN_EXCHANGE_JWK_KEY_SET_URL"`
	TokenExchangeIssuer       string          `yaml:"TOKEN_EXCHANGE_ISSUER_URL"`
	CloudEventBucket          string          `yaml:"CLOUDEVENT_BUCKET"`
	EphemeralBucket           string          `yaml:"EPHEMERAL_BUCKET"`
	ParquetBucket             string          `yaml:"PARQUET_BUCKET"`
	BlobBucket                string          `yaml:"BLOB_BUCKET"`
	S3AWSRegion               string          `yaml:"S3_AWS_REGION"`
	S3AWSAccessKeyID          string          `yaml:"S3_AWS_ACCESS_KEY_ID"`
	S3AWSSecretAccessKey      string          `yaml:"S3_AWS_SECRET_ACCESS_KEY"`
	Clickhouse                config.Settings `yaml:",inline"`
	IdentityAPIURL            string          `yaml:"IDENTITY_API_URL"`
	// SubjectRateLimitPerSecond is the per-pod request rate allowed to one
	// authenticated token subject (the developer license) on /query and on
	// /mcp, each counted separately. Empty means the default; 0 turns the
	// limit off. Kept as a string so "unset" and "0" stay distinct.
	SubjectRateLimitPerSecond string `yaml:"SUBJECT_RATE_LIMIT_PER_SECOND"`
	// SubjectRateLimitBurst is the burst on top of SubjectRateLimitPerSecond.
	// Empty means the default; 0 derives it as 2x the rate.
	SubjectRateLimitBurst string `yaml:"SUBJECT_RATE_LIMIT_BURST"`
	// FetchGRPCRequireJWT refuses gRPC calls (other than GetDefinition) whose
	// forwarded token is missing, invalid or does not grant the request. When
	// false those calls are counted in fetch_grpc_auth_total and still run.
	FetchGRPCRequireJWT bool `yaml:"FETCH_GRPC_REQUIRE_JWT"`
}

const (
	// DefaultSubjectRateLimitPerSecond is the per-pod, per-subject rate used
	// when SUBJECT_RATE_LIMIT_PER_SECOND is unset.
	DefaultSubjectRateLimitPerSecond = 50
	// DefaultSubjectRateLimitBurst is the per-pod, per-subject burst used
	// when SUBJECT_RATE_LIMIT_BURST is unset.
	DefaultSubjectRateLimitBurst = 150
)

// SubjectRateLimit returns the validated per-subject requests-per-second and
// burst. A rate of 0 means the limit is off. Negative or malformed values are
// an error.
func (s Settings) SubjectRateLimit() (float64, int, error) {
	rps, burst, err := httpmw.ParseRateLimit(s.SubjectRateLimitPerSecond, s.SubjectRateLimitBurst,
		DefaultSubjectRateLimitPerSecond, DefaultSubjectRateLimitBurst)
	if err != nil {
		return 0, 0, fmt.Errorf("SUBJECT_RATE_LIMIT_PER_SECOND/SUBJECT_RATE_LIMIT_BURST: %w", err)
	}
	return rps, burst, nil
}
