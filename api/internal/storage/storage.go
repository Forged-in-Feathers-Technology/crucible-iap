// SPDX-License-Identifier: AGPL-3.0-or-later
// Package storage wraps MinIO for state files, plan artifacts, and run logs.
package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/ponack/crucible-iap/internal/config"
)

type Client struct {
	mc              *minio.Client
	bucketState     string
	bucketArtifacts string
}

func New(cfg *config.Config) (*Client, error) {
	mc, err := minio.New(cfg.MinioEndpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(cfg.MinioAccessKey, cfg.MinioSecretKey, ""),
		Secure: cfg.MinioUseSSL,
	})
	if err != nil {
		return nil, fmt.Errorf("minio client: %w", err)
	}

	c := &Client{
		mc:              mc,
		bucketState:     cfg.MinioBucketState,
		bucketArtifacts: cfg.MinioBucketArtifacts,
	}

	if err := c.ensureBuckets(context.Background()); err != nil {
		return nil, err
	}

	return c, nil
}

func (c *Client) ensureBuckets(ctx context.Context) error {
	for _, bucket := range []string{c.bucketState, c.bucketArtifacts} {
		exists, err := c.mc.BucketExists(ctx, bucket)
		if err != nil {
			return fmt.Errorf("check bucket %s: %w", bucket, err)
		}
		if !exists {
			if err := c.mc.MakeBucket(ctx, bucket, minio.MakeBucketOptions{}); err != nil {
				return fmt.Errorf("create bucket %s: %w", bucket, err)
			}
			slog.Info("created bucket", "bucket", bucket)
		}

		// Enable versioning on state bucket for history
		if bucket == c.bucketState {
			if err := c.mc.EnableVersioning(ctx, bucket); err != nil {
				slog.Warn("could not enable versioning on state bucket", "err", err)
			}
		}
	}
	return nil
}

// ── State files ───────────────────────────────────────────────────────────────

func (c *Client) GetState(ctx context.Context, stackID string) (*minio.Object, error) {
	return c.mc.GetObject(ctx, c.bucketState, stateKey(stackID), minio.GetObjectOptions{})
}

func (c *Client) PutState(ctx context.Context, stackID string, r io.Reader, size int64) error {
	_, err := c.mc.PutObject(ctx, c.bucketState, stateKey(stackID), r, size,
		minio.PutObjectOptions{ContentType: "application/json"})
	return err
}

func (c *Client) DeleteState(ctx context.Context, stackID string) error {
	return c.mc.RemoveObject(ctx, c.bucketState, stateKey(stackID), minio.RemoveObjectOptions{})
}

func (c *Client) PutStateVersion(ctx context.Context, stackID, versionID string, data []byte) error {
	_, err := c.mc.PutObject(ctx, c.bucketState, stateVersionKey(stackID, versionID),
		bytes.NewReader(data), int64(len(data)),
		minio.PutObjectOptions{ContentType: "application/json"})
	return err
}

func (c *Client) GetStateVersion(ctx context.Context, stackID, versionID string) ([]byte, error) {
	obj, err := c.mc.GetObject(ctx, c.bucketState, stateVersionKey(stackID, versionID), minio.GetObjectOptions{})
	if err != nil {
		return nil, err
	}
	defer obj.Close()
	data, err := io.ReadAll(obj)
	if err != nil {
		resp := minio.ToErrorResponse(err)
		if resp.Code == "NoSuchKey" {
			return nil, nil
		}
		return nil, err
	}
	return data, nil
}

// ErrLegacyPulumiTooLarge marks a present object that exceeds the checkpoint limit.
var ErrLegacyPulumiTooLarge = errors.New("legacy Pulumi object exceeds size limit")

// LegacyPulumiObject contains one exact read and its matching object metadata.
type LegacyPulumiObject struct {
	Data         []byte
	LastModified time.Time
	VersionID    string
	ETag         string
}

// ReadLegacyPulumi reads an internally generated legacy state key. A nil
// result means a missing key in a verified state bucket. Reads that lose a
// race with a replacement or deletion never turn into a missing result.
func (c *Client) ReadLegacyPulumi(ctx context.Context, key string, limit int64) (*LegacyPulumiObject, error) {
	info, err := c.mc.StatObject(ctx, c.bucketState, key, minio.StatObjectOptions{})
	if err != nil {
		if minio.ToErrorResponse(err).Code == "NoSuchKey" {
			// S3 HEAD responses can omit the error body, causing the client
			// to infer NoSuchKey even when the bucket itself is unavailable.
			exists, bucketErr := c.mc.BucketExists(ctx, c.bucketState)
			if bucketErr == nil && exists {
				return nil, nil
			}
		}
		return nil, errors.New("legacy Pulumi object metadata unavailable")
	}
	if info.Size > limit {
		return nil, ErrLegacyPulumiTooLarge
	}
	opts := minio.GetObjectOptions{VersionID: info.VersionID}
	if err := opts.SetMatchETag(info.ETag); err != nil {
		return nil, errors.New("legacy Pulumi object has no stable identity")
	}
	core := minio.Core{Client: c.mc}
	body, got, _, err := core.GetObject(ctx, c.bucketState, key, opts)
	if err != nil {
		return nil, errors.New("legacy Pulumi object read failed")
	}
	defer body.Close()
	if !sameLegacyObject(info, got) {
		return nil, errors.New("legacy Pulumi object changed during read")
	}
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, errors.New("legacy Pulumi object read failed")
	}
	if int64(len(data)) > limit {
		return nil, ErrLegacyPulumiTooLarge
	}
	latest, err := c.mc.StatObject(ctx, c.bucketState, key, minio.StatObjectOptions{})
	if err != nil || int64(len(data)) != info.Size || !sameLegacyObject(info, latest) {
		return nil, errors.New("legacy Pulumi object changed during read")
	}
	return &LegacyPulumiObject{Data: data, LastModified: info.LastModified, VersionID: info.VersionID, ETag: info.ETag}, nil
}

func sameLegacyObject(a, b minio.ObjectInfo) bool {
	return !a.LastModified.IsZero() && a.LastModified.Equal(b.LastModified) &&
		a.ETag == b.ETag && a.VersionID == b.VersionID && a.Size == b.Size
}

// ── Plan artifacts ────────────────────────────────────────────────────────────

func (c *Client) PutPlan(ctx context.Context, runID string, data []byte) error {
	_, err := c.mc.PutObject(ctx, c.bucketArtifacts, planKey(runID),
		bytes.NewReader(data), int64(len(data)),
		minio.PutObjectOptions{ContentType: "application/octet-stream"})
	return err
}

func (c *Client) GetPlan(ctx context.Context, runID string) (*minio.Object, error) {
	return c.mc.GetObject(ctx, c.bucketArtifacts, planKey(runID), minio.GetObjectOptions{})
}

func (c *Client) DeletePlan(ctx context.Context, runID string) error {
	return c.mc.RemoveObject(ctx, c.bucketArtifacts, planKey(runID), minio.RemoveObjectOptions{})
}

func (c *Client) PutPlanJSON(ctx context.Context, runID string, data []byte) error {
	_, err := c.mc.PutObject(ctx, c.bucketArtifacts, planJSONKey(runID),
		bytes.NewReader(data), int64(len(data)),
		minio.PutObjectOptions{ContentType: "application/json"})
	return err
}

func (c *Client) GetPlanJSON(ctx context.Context, runID string) ([]byte, error) {
	obj, err := c.mc.GetObject(ctx, c.bucketArtifacts, planJSONKey(runID), minio.GetObjectOptions{})
	if err != nil {
		return nil, err
	}
	defer obj.Close()
	return io.ReadAll(obj)
}

// ── Run logs ──────────────────────────────────────────────────────────────────

// AppendLog writes the full log output for a completed run.
func (c *Client) PutLog(ctx context.Context, runID string, data []byte) error {
	_, err := c.mc.PutObject(ctx, c.bucketArtifacts, logKey(runID),
		bytes.NewReader(data), int64(len(data)),
		minio.PutObjectOptions{ContentType: "text/plain"})
	return err
}

// GetLog returns a reader for the archived log of a finished run.
func (c *Client) GetLog(ctx context.Context, runID string) (*minio.Object, error) {
	return c.mc.GetObject(ctx, c.bucketArtifacts, logKey(runID), minio.GetObjectOptions{})
}

func (c *Client) DeleteLog(ctx context.Context, runID string) error {
	return c.mc.RemoveObject(ctx, c.bucketArtifacts, logKey(runID), minio.RemoveObjectOptions{})
}

// DeleteArtifacts removes both the plan artifact and the log for a run.
// Errors from individual deletes are ignored so a missing object doesn't
// block cleanup of the other.
func (c *Client) DeleteArtifacts(ctx context.Context, runID string) error {
	_ = c.DeletePlan(ctx, runID)
	_ = c.DeleteLog(ctx, runID)
	return nil
}

// ── Registry modules ──────────────────────────────────────────────────────────

func (c *Client) PutModule(ctx context.Context, key string, r io.Reader, size int64) error {
	_, err := c.mc.PutObject(ctx, c.bucketArtifacts, key, r, size,
		minio.PutObjectOptions{ContentType: "application/gzip"})
	return err
}

func (c *Client) GetModule(ctx context.Context, key string) (*minio.Object, error) {
	return c.mc.GetObject(ctx, c.bucketArtifacts, key, minio.GetObjectOptions{})
}

func (c *Client) DeleteModule(ctx context.Context, key string) error {
	return c.mc.RemoveObject(ctx, c.bucketArtifacts, key, minio.RemoveObjectOptions{})
}

// ── Provider cache ────────────────────────────────────────────────────────────

// Provider cache objects live under provider-cache/<orgID>/<rel>. Flat legacy
// keys (provider-cache/<rel>, written before orgs were separated) are never
// read, listed, copied or deleted: any org could have written them (D-12).
const providerCachePrefix = "provider-cache/"

var (
	// ErrInvalidCacheKey is returned for an org ID or relative key that fails the key rules.
	ErrInvalidCacheKey = errors.New("invalid provider cache key")
	// ErrCacheMiss is returned when the requested cache object does not exist.
	ErrCacheMiss = errors.New("provider cache miss")
)

// cacheSegRE is the class every key segment must match. runner/entrypoint.sh
// carries the identical pattern as CACHE_SEG_RE; a runner test keeps them equal.
var cacheSegRE = regexp.MustCompile(`^[A-Za-z0-9._+:@~-]+$`)

const maxCacheKeyLen = 1024

// ProviderCacheKey builds the object key for an org's cache entry and rejects
// anything that could leave the org prefix or is not a plain relative path.
func ProviderCacheKey(orgID, rel string) (string, error) {
	if len(orgID) != 36 {
		return "", ErrInvalidCacheKey
	}
	if _, err := uuid.Parse(orgID); err != nil {
		return "", ErrInvalidCacheKey
	}
	if rel == "" || len(rel) > maxCacheKeyLen || strings.HasPrefix(rel, "/") {
		return "", ErrInvalidCacheKey
	}
	for _, seg := range strings.Split(rel, "/") {
		if seg == "" || seg == "." || seg == ".." || !cacheSegRE.MatchString(seg) {
			return "", ErrInvalidCacheKey
		}
	}
	return providerCachePrefix + strings.ToLower(orgID) + "/" + rel, nil
}

// ListProviderCache returns the relative provider keys stored for one org,
// optionally filtered by platform (e.g. "linux_amd64"). An empty platform
// returns all of the org's keys.
func (c *Client) ListProviderCache(ctx context.Context, orgID, platform string) ([]string, error) {
	prefix, err := ProviderCacheKey(orgID, "x")
	if err != nil {
		return nil, err
	}
	prefix = strings.TrimSuffix(prefix, "x")
	var keys []string
	for obj := range c.mc.ListObjects(ctx, c.bucketArtifacts, minio.ListObjectsOptions{
		Prefix:    prefix,
		Recursive: true,
	}) {
		if obj.Err != nil {
			return nil, obj.Err
		}
		rel := strings.TrimPrefix(obj.Key, prefix)
		if _, err := ProviderCacheKey(orgID, rel); err != nil {
			continue
		}
		if platform == "" || strings.Contains(rel, "/"+platform+"/") {
			keys = append(keys, rel)
		}
	}
	return keys, nil
}

// GetProviderCache streams one cached provider binary of an org. The returned
// reader must be closed by the caller. A missing object is ErrCacheMiss.
func (c *Client) GetProviderCache(ctx context.Context, orgID, rel string) (io.ReadCloser, error) {
	key, err := ProviderCacheKey(orgID, rel)
	if err != nil {
		return nil, err
	}
	if _, err := c.mc.StatObject(ctx, c.bucketArtifacts, key, minio.StatObjectOptions{}); err != nil {
		if minio.ToErrorResponse(err).Code == "NoSuchKey" {
			return nil, ErrCacheMiss
		}
		return nil, err
	}
	return c.mc.GetObject(ctx, c.bucketArtifacts, key, minio.GetObjectOptions{})
}

// PutProviderCache stores a provider binary under the org's prefix. size may
// be -1 if unknown (MinIO will use multipart upload automatically).
func (c *Client) PutProviderCache(ctx context.Context, orgID, rel string, r io.Reader, size int64) error {
	key, err := ProviderCacheKey(orgID, rel)
	if err != nil {
		return err
	}
	_, err = c.mc.PutObject(ctx, c.bucketArtifacts, key, r, size,
		minio.PutObjectOptions{ContentType: "application/octet-stream"})
	return err
}

// ── Object key helpers ────────────────────────────────────────────────────────

func stateKey(stackID string) string { return stackID + "/terraform.tfstate" }
func stateVersionKey(stackID, versionID string) string {
	return stackID + "/versions/" + versionID + ".json"
}
func planKey(runID string) string     { return "plans/" + runID + ".tfplan" }
func planJSONKey(runID string) string { return "plans/" + runID + ".json" }
func logKey(runID string) string      { return "logs/" + runID + ".log" }

// Registry objects live under the publishing organization's own prefix. Rows
// written by earlier versions keep their stored storage_key, which is never
// written again.
const registryPrefix = "org-registry/"

// ModuleKey builds the object key for a module version published by orgID.
func ModuleKey(orgID, namespace, name, provider, version string) (string, error) {
	return registryKey(orgID, "modules", namespace, name, provider, version+".tar.gz")
}

// ProviderKey builds the object key for a provider platform published by orgID.
func ProviderKey(orgID, namespace, providerType, version, osName, arch string) (string, error) {
	filename := fmt.Sprintf("terraform-provider-%s_%s_%s_%s.zip", providerType, version, osName, arch)
	return registryKey(orgID, "providers", namespace, providerType, version, osName+"_"+arch, filename)
}

// registryKey rejects any segment that could leave the organization's prefix.
func registryKey(orgID, kind string, segments ...string) (string, error) {
	if _, err := uuid.Parse(orgID); err != nil || len(orgID) != 36 {
		return "", ErrInvalidRegistryKey
	}
	for _, seg := range segments {
		if seg == "." || seg == ".." || !cacheSegRE.MatchString(seg) {
			return "", ErrInvalidRegistryKey
		}
	}
	return registryPrefix + strings.ToLower(orgID) + "/" + kind + "/" + strings.Join(segments, "/"), nil
}

// ErrInvalidRegistryKey reports coordinates that cannot form an object key.
var ErrInvalidRegistryKey = errors.New("invalid registry coordinates")

func (c *Client) PutProvider(ctx context.Context, key string, r io.Reader, size int64) error {
	_, err := c.mc.PutObject(ctx, c.bucketArtifacts, key, r, size,
		minio.PutObjectOptions{ContentType: "application/zip"})
	return err
}

func (c *Client) GetProvider(ctx context.Context, key string) (*minio.Object, error) {
	return c.mc.GetObject(ctx, c.bucketArtifacts, key, minio.GetObjectOptions{})
}

func (c *Client) DeleteProvider(ctx context.Context, key string) error {
	return c.mc.RemoveObject(ctx, c.bucketArtifacts, key, minio.RemoveObjectOptions{})
}
