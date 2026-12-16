// SPDX-License-Identifier: AGPL-3.0-or-later
package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"sort"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/ponack/crucible-iap/internal/config"
)

// MigrateMinIO copies the current objects in Crucible's state and artifact
// buckets from the legacy MinIO endpoint to the configured target. The default
// mode is read-only; apply copies each object and verifies it by reading both
// sides and comparing byte counts and SHA-256 hashes. It never deletes data.
func MigrateMinIO(ctx context.Context, cfg *config.Config, apply bool, output io.Writer) error {
	source, err := newMigrationClient(cfg.MinioMigrationSourceEndpoint, cfg.MinioMigrationSourceUseSSL, cfg)
	if err != nil {
		return fmt.Errorf("create MinIO source client: %w", err)
	}
	target, err := newMigrationClient(cfg.MinioEndpoint, cfg.MinioUseSSL, cfg)
	if err != nil {
		return fmt.Errorf("create object-store target client: %w", err)
	}

	mode := "DRY RUN"
	if apply {
		mode = "APPLY"
	}
	fmt.Fprintf(output, "%s: current objects only; source objects and volumes will not be deleted\n", mode)
	for _, bucket := range []string{cfg.MinioBucketState, cfg.MinioBucketArtifacts} {
		if bucket == "" {
			return fmt.Errorf("bucket name is empty")
		}
		if err := migrateBucket(ctx, source, target, bucket, bucket == cfg.MinioBucketState, apply, output); err != nil {
			return fmt.Errorf("bucket %s: %w", bucket, err)
		}
	}
	return nil
}

func newMigrationClient(endpoint string, secure bool, cfg *config.Config) (*minio.Client, error) {
	if endpoint == "" {
		return nil, fmt.Errorf("endpoint is empty")
	}
	if cfg.MinioAccessKey == "" || cfg.MinioSecretKey == "" {
		return nil, fmt.Errorf("MINIO_ACCESS_KEY and MINIO_SECRET_KEY are required")
	}
	return minio.New(endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(cfg.MinioAccessKey, cfg.MinioSecretKey, ""),
		Secure: secure,
		Region: "us-east-1",
	})
}

func migrateBucket(ctx context.Context, source, target *minio.Client, bucket string, enableVersioning, apply bool, output io.Writer) error {
	exists, err := source.BucketExists(ctx, bucket)
	if err != nil {
		return fmt.Errorf("check source bucket: %w", err)
	}
	if !exists {
		return fmt.Errorf("source bucket does not exist")
	}

	objects, totalBytes, err := listMigrationObjects(ctx, source, bucket)
	if err != nil {
		return fmt.Errorf("list source objects: %w", err)
	}
	if !apply {
		fmt.Fprintf(output, "would copy %d objects (%d bytes) from %s\n", len(objects), totalBytes, bucket)
		return nil
	}

	exists, err = target.BucketExists(ctx, bucket)
	if err != nil {
		return fmt.Errorf("check target bucket: %w", err)
	}
	if !exists {
		if err := target.MakeBucket(ctx, bucket, minio.MakeBucketOptions{Region: "us-east-1"}); err != nil {
			return fmt.Errorf("create target bucket: %w", err)
		}
	}

	expected := make(map[string]struct{}, len(objects))
	for _, object := range objects {
		expected[object.Key] = struct{}{}
		if err := copyAndVerifyObject(ctx, source, target, bucket, object); err != nil {
			return fmt.Errorf("object %q: %w", object.Key, err)
		}
	}
	if err := verifyTargetInventory(ctx, target, bucket, expected); err != nil {
		return fmt.Errorf("verify target inventory: %w", err)
	}

	if enableVersioning {
		if err := target.EnableVersioning(ctx, bucket); err != nil {
			return fmt.Errorf("enable target state-bucket versioning: %w", err)
		}
	}
	fmt.Fprintf(output, "copied and verified %d objects (%d bytes) in %s\n", len(objects), totalBytes, bucket)
	return nil
}

func listMigrationObjects(ctx context.Context, client *minio.Client, bucket string) ([]minio.ObjectInfo, int64, error) {
	var objects []minio.ObjectInfo
	var total int64
	for object := range client.ListObjects(ctx, bucket, minio.ListObjectsOptions{Recursive: true}) {
		if object.Err != nil {
			return nil, 0, object.Err
		}
		objects = append(objects, object)
		total += object.Size
	}
	sort.Slice(objects, func(i, j int) bool { return objects[i].Key < objects[j].Key })
	return objects, total, nil
}

func copyAndVerifyObject(ctx context.Context, source, target *minio.Client, bucket string, listed minio.ObjectInfo) error {
	info, err := source.StatObject(ctx, bucket, listed.Key, minio.StatObjectOptions{})
	if err != nil {
		return fmt.Errorf("stat source: %w", err)
	}
	reader, err := source.GetObject(ctx, bucket, listed.Key, minio.GetObjectOptions{VersionID: info.VersionID})
	if err != nil {
		return fmt.Errorf("read source: %w", err)
	}
	defer reader.Close()

	sourceHash := sha256.New()
	counted := &countingReader{reader: io.TeeReader(reader, sourceHash)}
	_, err = target.PutObject(ctx, bucket, listed.Key, counted, info.Size, minio.PutObjectOptions{
		ContentType:     info.ContentType,
		ContentEncoding: info.Metadata.Get("Content-Encoding"),
		UserMetadata:    map[string]string(info.UserMetadata),
	})
	if err != nil {
		return fmt.Errorf("write target: %w", err)
	}
	if counted.count != info.Size {
		return fmt.Errorf("source size changed while copying: expected %d bytes, read %d", info.Size, counted.count)
	}

	copied, err := target.GetObject(ctx, bucket, listed.Key, minio.GetObjectOptions{})
	if err != nil {
		return fmt.Errorf("read target: %w", err)
	}
	defer copied.Close()
	targetHash := sha256.New()
	targetBytes, err := io.Copy(targetHash, copied)
	if err != nil {
		return fmt.Errorf("download target for verification: %w", err)
	}
	if err := verifyCopiedObject(counted.count, sourceHash.Sum(nil), targetBytes, targetHash.Sum(nil)); err != nil {
		return err
	}
	return nil
}

func verifyTargetInventory(ctx context.Context, target *minio.Client, bucket string, expected map[string]struct{}) error {
	seen := make(map[string]struct{}, len(expected))
	for object := range target.ListObjects(ctx, bucket, minio.ListObjectsOptions{Recursive: true}) {
		if object.Err != nil {
			return object.Err
		}
		seen[object.Key] = struct{}{}
	}
	return compareObjectInventory(expected, seen)
}

func verifyCopiedObject(sourceBytes int64, sourceHash []byte, targetBytes int64, targetHash []byte) error {
	if targetBytes != sourceBytes {
		return fmt.Errorf("target size mismatch: source %d bytes, target %d bytes", sourceBytes, targetBytes)
	}
	if !equalHash(sourceHash, targetHash) {
		return fmt.Errorf("SHA-256 mismatch after copy")
	}
	return nil
}

func compareObjectInventory(expected, seen map[string]struct{}) error {
	for key := range seen {
		if _, ok := expected[key]; !ok {
			return fmt.Errorf("unexpected target object %q", key)
		}
	}
	for key := range expected {
		if _, ok := seen[key]; !ok {
			return fmt.Errorf("target is missing object %q", key)
		}
	}
	return nil
}

type countingReader struct {
	reader io.Reader
	count  int64
}

func (r *countingReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	r.count += int64(n)
	return n, err
}

func equalHash(a, b []byte) bool {
	return bytes.Equal(a, b)
}
