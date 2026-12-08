package testutil

import (
	"net/url"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/minio"
	"github.com/testcontainers/testcontainers-go/wait"
)

func CreateS3(t *testing.T) *url.URL {
	// Our own build of MinIO. Upstream withdrew minio/minio from Docker Hub on
	// 2026-09-11 -- every tag, pinned releases included -- and archived the
	// project, so there is no public image left to pull. fil-forge/minio builds
	// it from source at the tag below.
	//
	// The module waits for MinIO to be live, which it is before it can serve:
	// a bucket created in that gap fails with 503. The cluster check passes
	// once MinIO can take writes.
	container, err := minio.Run(t.Context(), "ghcr.io/fil-forge/minio:RELEASE.2025-10-15T17-29-55Z",
		testcontainers.WithWaitStrategy(
			wait.ForHTTP("/minio/health/cluster").WithPort("9000/tcp").WithStartupTimeout(30*time.Second),
		),
	)
	testcontainers.CleanupContainer(t, container)
	require.NoError(t, err)

	endpoint, err := container.ConnectionString(t.Context())
	require.NoError(t, err)

	t.Logf("S3 listening on: http://%s", endpoint)
	return Must(url.Parse("http://" + endpoint))(t)
}

func NewS3Client(t *testing.T, endpoint *url.URL) *s3.Client {
	cfg, err := config.LoadDefaultConfig(
		t.Context(),
		config.WithCredentialsProvider(credentials.StaticCredentialsProvider{
			Value: aws.Credentials{
				AccessKeyID:     "minioadmin",
				SecretAccessKey: "minioadmin",
			},
		}),
		func(o *config.LoadOptions) error {
			o.Region = "us-east-1"
			return nil
		},
	)
	require.NoError(t, err)

	return s3.NewFromConfig(cfg, func(o *s3.Options) {
		base := endpoint.String()
		o.BaseEndpoint = &base
		o.UsePathStyle = true
	})
}
