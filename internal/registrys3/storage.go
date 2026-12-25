// Package registrys3 defines the storage contract shared by the installer
// and skalid. Application buckets always use the separate b- prefix.
package registrys3

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/Hinkolas/skali/internal/platform"
)

const (
	Bucket     = "skali-registry"
	Region     = "us-east-1"
	Secret     = "skali-registry-s3"
	Access     = "REGISTRY_STORAGE_S3_ACCESSKEY"
	Key        = "REGISTRY_STORAGE_S3_SECRETKEY"
	HTTPSecret = "REGISTRY_HTTP_SECRET"
)

type Gateway interface {
	ServiceAddress(context.Context, string, string, int) (string, error)
}

// Check must succeed as the registry identity, including on a previously
// initialized cluster where the existence of the Secret proves nothing.
func Check(ctx context.Context, gateway Gateway, access, key string) error {
	if access == "" || key == "" {
		return errors.New("missing registry S3 credentials")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	address, err := gateway.ServiceAddress(ctx, platform.Namespace, platform.S3Service, platform.S3Port)
	if err != nil {
		return err
	}
	client, err := minio.New(address, &minio.Options{
		Transport:    http.DefaultTransport,
		Creds:        credentials.NewStaticV4(access, key, ""),
		Region:       Region,
		BucketLookup: minio.BucketLookupPath,
	})
	if err != nil {
		return err
	}
	for obj := range client.ListObjects(ctx, Bucket, minio.ListObjectsOptions{MaxKeys: 1, Recursive: true}) {
		return obj.Err
	}
	return ctx.Err()
}
