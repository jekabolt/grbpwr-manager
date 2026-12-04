package bucket

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// LEGACY LIBRARY SOURCE (lekalo prod, 04.12).
//
// A copied team database keeps library_file.object_key / preview_object_key exactly as the old
// installation wrote them: `<its base folder>/files-library/...` (grbpwr: `grbpwr-com/...`). Those
// objects are PRIVATE and live in the OLD bucket, so neither our bucket (key does not exist there)
// nor the public read-only host (BUCKET_S3_READONLY_HOSTS, lane B8 — public objects only, and
// isAllowedReadOnlyKey refuses files-library on purpose) can serve them.
//
// BUCKET_S3_LEGACY_BUCKET_NAME + BUCKET_S3_LEGACY_BASE_FOLDER route library READS of keys under that
// base folder to the old bucket: GetObject and presigned GET only. Routing is by key prefix, not
// «try ours, then theirs», because a presign makes no network call and cannot see a miss.
//
// Invariants (B8): nothing here writes, overwrites, moves or deletes in the legacy bucket — uploads
// keep going to our bucket under our own base folder (so a note edited after the copy gets a new key
// in our bucket), and RemoveObjectsByKeys keeps addressing our bucket only. Team #1 only in teams mode.
// Both variables empty = nothing changes.

// legacyLibraryConfigured: both halves of the routing are set.
func (c *Config) legacyLibraryConfigured() bool {
	return c != nil && strings.TrimSpace(c.LegacyBucketName) != "" && legacyFolder(c) != ""
}

func legacyFolder(c *Config) string {
	return strings.Trim(strings.TrimSpace(c.LegacyBaseFolder), "/")
}

// legacyEndpoint is the legacy bucket's S3 endpoint: its own when set, ours otherwise.
func (c *Config) legacyEndpoint() string {
	if e := strings.TrimSpace(c.LegacyEndpoint); e != "" {
		return e
	}
	return c.S3Endpoint
}

// ValidateLegacyLibrary is the boot check of the legacy library source. Empty = nil.
func ValidateLegacyLibrary(c *Config) error {
	if c == nil {
		return nil
	}
	name, folder := strings.TrimSpace(c.LegacyBucketName), legacyFolder(c)
	ak, sk := strings.TrimSpace(c.LegacyAccessKey), strings.TrimSpace(c.LegacySecretAccessKey)
	if name == "" && folder == "" && ak == "" && sk == "" && strings.TrimSpace(c.LegacyEndpoint) == "" {
		return nil
	}
	if name == "" || folder == "" {
		return fmt.Errorf("BUCKET_S3_LEGACY_BUCKET_NAME and BUCKET_S3_LEGACY_BASE_FOLDER must be set together")
	}
	if (ak == "") != (sk == "") {
		return fmt.Errorf("BUCKET_S3_LEGACY_ACCESS_KEY and BUCKET_S3_LEGACY_SECRET_ACCESS_KEY must be set together")
	}
	if strings.Contains(folder, "/") || folder == "." || folder == ".." || folder == libraryFolder {
		return fmt.Errorf("BUCKET_S3_LEGACY_BASE_FOLDER %q must be one plain folder name", folder)
	}
	if strings.EqualFold(folder, strings.Trim(strings.TrimSpace(c.BaseFolder), "/")) {
		return fmt.Errorf("BUCKET_S3_LEGACY_BASE_FOLDER %q is this server's own BUCKET_BASE_FOLDER: "+
			"every new library file would be read from the legacy bucket", folder)
	}
	own := configuredURLHost(c.S3Endpoint) + "/" + strings.ToLower(strings.TrimSpace(c.S3BucketName))
	legacy := configuredURLHost(c.legacyEndpoint()) + "/" + strings.ToLower(name)
	if own == legacy {
		return fmt.Errorf("BUCKET_S3_LEGACY_BUCKET_NAME %q is this server's own write bucket", name)
	}
	return nil
}

// newLegacyLibraryClient builds the read client of the legacy bucket: its own credentials when set,
// ours otherwise (one DO account, an account-wide key reads both). No network call.
func newLegacyLibraryClient(c *Config) (*minio.Client, error) {
	ak, sk := strings.TrimSpace(c.LegacyAccessKey), strings.TrimSpace(c.LegacySecretAccessKey)
	if ak == "" {
		ak, sk = c.S3AccessKey, c.S3SecretAccessKey
	}
	cli, err := minio.New(c.legacyEndpoint(), &minio.Options{
		Creds:  credentials.NewStaticV4(ak, sk, ""),
		Secure: true,
	})
	if err != nil {
		return nil, fmt.Errorf("legacy library client: %w", err)
	}
	return cli, nil
}

// isLegacyLibraryKey: the key sits under the legacy base folder (the caller has already passed the
// files-library segment gate).
func (c *Config) isLegacyLibraryKey(key string) bool {
	if !c.legacyLibraryConfigured() {
		return false
	}
	return strings.HasPrefix(strings.ToLower(key), strings.ToLower(legacyFolder(c))+"/")
}

// libraryReadSource answers «which client and bucket serve a READ of this library key». Our own
// bucket for every key that is not under the legacy base folder (today's path), and also for one
// that is when the team in ctx may not read the legacy installation.
func (b *Bucket) libraryReadSource(ctx context.Context, key string) (*minio.Client, string, error) {
	if !b.Config.isLegacyLibraryKey(key) || !b.Config.readOnlyHonoured(ctx) {
		return b.Client, b.S3BucketName, nil
	}
	b.legacyLibOnce.Do(func() {
		b.legacyLibCli, b.legacyLibErr = newLegacyLibraryClient(b.Config)
	})
	if b.legacyLibErr != nil {
		return nil, "", b.legacyLibErr
	}
	return b.legacyLibCli, strings.TrimSpace(b.LegacyBucketName), nil
}

// logLegacyLibrary is the boot line of the legacy source: one INFO when it is reachable, one WARN
// when it is not. Never fatal — today's reads keep working without it.
func logLegacyLibrary(c *Config) {
	if !c.legacyLibraryConfigured() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	log := slog.Default()
	cli, err := newLegacyLibraryClient(c)
	if err == nil {
		var ok bool
		ok, err = cli.BucketExists(ctx, strings.TrimSpace(c.LegacyBucketName))
		if err == nil && !ok {
			err = fmt.Errorf("bucket does not exist")
		}
	}
	attrs := []any{
		slog.String("bucket", strings.TrimSpace(c.LegacyBucketName)),
		slog.String("endpoint", c.legacyEndpoint()),
		slog.String("base_folder", legacyFolder(c)),
		slog.Bool("own_credentials", strings.TrimSpace(c.LegacyAccessKey) != ""),
	}
	if err != nil {
		log.WarnContext(ctx, "legacy library bucket is not reachable; old library files will not open",
			append(attrs, slog.String("err", err.Error()))...)
		return
	}
	log.InfoContext(ctx, "legacy library bucket verified (read-only)", attrs...)
}
