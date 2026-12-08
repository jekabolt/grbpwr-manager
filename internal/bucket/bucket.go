package bucket

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/dependency"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

type Config struct {
	S3AccessKey       string `mapstructure:"s3_access_key"`
	S3SecretAccessKey string `mapstructure:"s3_secret_access_key"`
	S3Endpoint        string `mapstructure:"s3_endpoint"`
	S3BucketName      string `mapstructure:"s3_bucket_name"`
	S3BucketLocation  string `mapstructure:"s3_bucket_location"`
	BaseFolder        string `mapstructure:"base_folder"`
	SubdomainEndpoint string `mapstructure:"subdomain_endpoint"`
	// ReadOnlyHosts (BUCKET_S3_READONLY_HOSTS): comma-separated hosts of another installation's
	// files that this one may READ but never change (see readonly.go). Empty = today's behaviour.
	ReadOnlyHosts string `mapstructure:"readonly_hosts"`
	// ReadOnlyBuckets (BUCKET_S3_READONLY_BUCKETS): optional comma-separated `endpoint/bucket` pairs
	// of the read-only installation's storage. Boot is refused when our own write endpoint + bucket is
	// one of them — the guard for a CDN host that differs from the S3 host. Empty = no check.
	ReadOnlyBuckets string `mapstructure:"readonly_buckets"`
	// Legacy library source (library_legacy.go): library keys under LegacyBaseFolder are READ from
	// LegacyBucketName (BUCKET_S3_LEGACY_*). Endpoint and keys default to ours. Empty = today's behaviour.
	LegacyBucketName      string `mapstructure:"legacy_bucket_name"`
	LegacyBaseFolder      string `mapstructure:"legacy_base_folder"`
	LegacyEndpoint        string `mapstructure:"legacy_endpoint"`
	LegacyAccessKey       string `mapstructure:"legacy_access_key"`
	LegacySecretAccessKey string `mapstructure:"legacy_secret_access_key"`
	// TeamsMode is set by the app (PLATFORM_MYSQL_DSN present), not by env: with it on, the
	// read-only hosts are honoured for team #1 only.
	TeamsMode bool `mapstructure:"-"`
}

// String renders the config with the S3 credentials redacted so an accidental %v/%+v/%s of the bucket
// config — in a log line, an error, or a test print — can never leak the access/secret keys (problem
// 007). fmt routes %v, %+v and %s through Stringer, so all three are covered.
func (c Config) String() string {
	return fmt.Sprintf("bucket.Config{S3AccessKey:%s S3SecretAccessKey:%s S3Endpoint:%s S3BucketName:%s "+
		"S3BucketLocation:%s BaseFolder:%s SubdomainEndpoint:%s ReadOnlyHosts:%s ReadOnlyBuckets:%s "+
		"LegacyBucketName:%s LegacyBaseFolder:%s LegacyEndpoint:%s LegacyAccessKey:%s LegacySecretAccessKey:%s}",
		redactSecret(c.S3AccessKey), redactSecret(c.S3SecretAccessKey), c.S3Endpoint, c.S3BucketName,
		c.S3BucketLocation, c.BaseFolder, c.SubdomainEndpoint, c.ReadOnlyHosts, c.ReadOnlyBuckets,
		c.LegacyBucketName, c.LegacyBaseFolder, c.LegacyEndpoint, redactSecret(c.LegacyAccessKey),
		redactSecret(c.LegacySecretAccessKey))
}

// redactSecret masks a secret value while preserving whether it was set (empty stays empty so an
// unconfigured field is still visible as such).
func redactSecret(s string) string {
	if s == "" {
		return ""
	}
	return "***REDACTED***"
}

type Bucket struct {
	*minio.Client
	*Config
	ms dependency.Media
	// legacyHTTP reads objects from a read-only host; nil = a default client (tests inject one).
	legacyHTTP *http.Client
	// proxyMax caps one proxied object; 0 = MaxProxyObjectBytes (tests lower it).
	proxyMax int64
	// proxyOnce/proxyHTTP: the one guarded client of read-only proxy reads (proxyClient).
	proxyOnce sync.Once
	proxyHTTP *http.Client
	// meter counts and caps each team's bytes (meter.go); empty = off. Atomic: the app turns it on
	// after workers that write the bucket have started.
	meter atomic.Pointer[meterBox]
	// signer signs the urls of private team files (teamsign.go, lane X13); built on first use.
	signer teamURLSigner
	// teamByID is the uncached control-plane read used immediately before a file link or proxy read.
	// Nil in teams mode fails closed. It is wired once at boot, before the server starts.
	teamByID func(context.Context, int64) (tenant.Team, error)
	// legacyLib*: the read client of the legacy library bucket (library_legacy.go), built on first use.
	legacyLibOnce sync.Once
	legacyLibCli  *minio.Client
	legacyLibErr  error
}

// UseTeamLookup installs the uncached control-plane lookup used by file-read revocation gates.
// It must not be a cached tenant.Directory lookup.
func (b *Bucket) UseTeamLookup(byID func(context.Context, int64) (tenant.Team, error)) {
	b.teamByID = byID
}

func New(c *Config, mediaStore dependency.Media) (dependency.FileStore, error) {
	if err := ValidateReadOnly(c); err != nil {
		return nil, err
	}
	if err := ValidateLegacyLibrary(c); err != nil {
		return nil, err
	}
	cli, err := minio.New(c.S3Endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(c.S3AccessKey, c.S3SecretAccessKey, ""),
		Secure: true,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to initialize MinIO client: %w", err)
	}

	// Validate credentials/endpoint connectivity at boot so the app fails fast
	// instead of appearing healthy and failing on the first upload at runtime.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	exists, err := cli.BucketExists(ctx, c.S3BucketName)
	if err != nil {
		return nil, fmt.Errorf("bucket connectivity check failed: %w", err)
	}
	if !exists {
		return nil, fmt.Errorf("bucket connectivity check failed: configured bucket %q does not exist", c.S3BucketName)
	}
	slog.Default().InfoContext(ctx, "bucket connectivity verified",
		slog.String("bucket", c.S3BucketName),
		slog.String("endpoint", c.S3Endpoint),
	)
	logLegacyLibrary(c)

	return &Bucket{
		Client: cli,
		Config: c,
		ms:     mediaStore,
	}, nil
}

func (b *Bucket) GetBaseFolder() string {
	return b.BaseFolder
}

// ObjectKeyFromStoredURL достаёт ключ объекта из СОХРАНЁННОГО https-url — того, что лежит в
// колонке медиа/выкройки и был записан этим же бакетом.
//
// ⚠ ЭТО РАЗБОР ПУТИ, А НЕ РЕШЕНИЕ О ПРАВЕ ЧИТАТЬ. Гард стоит там, где происходит обращение к S3:
// GetManagedObject отказывает на ключе вне разрешённых сегментов ДО сети, а DeleteObjects идёт
// через managedObjectKeyFromURL, который сверяет хост с настроенным. Здесь проверяется ровно то,
// без чего ключа нет вовсе: https, непустой хост, непустой путь.
//
// ФУНКЦИЯ ЖИВЁТ ЗДЕСЬ, ПОТОМУ ЧТО ЧИТАТЕЛЕЙ У НЕЁ ТРИ И ОНИ В РАЗНЫХ ЯРУСАХ: экспорт архива
// тех-карты, кроп кадра в admin и производные плейграунда в designgen. Копия в apisrv/admin
// заставила бы designgen импортировать слой API ради двадцати строк разбора url — то есть
// перевернуть зависимость ради функции, которая про бакет и ни про что больше.
func ObjectKeyFromStoredURL(rawURL string) (string, error) {
	raw := strings.TrimSpace(rawURL)
	if raw == "" {
		return "", errors.New("the row carries no object url")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("parse object url %q: %w", raw, err)
	}
	if u.Scheme != "https" || u.Host == "" {
		return "", fmt.Errorf("object url %q is not a managed https url", raw)
	}
	key := strings.Trim(u.Path, "/")
	if key == "" {
		return "", fmt.Errorf("object url %q carries no key", raw)
	}
	return key, nil
}

// objectKeyFromURL derives the S3 object key encoded in a URL path. Ownership is deliberately not
// decided here; managedObjectKeyFromURL additionally verifies the configured CDN/origin host before
// DeleteObjects performs an external side effect.
//
// ОДНА РЕАЛИЗАЦИЯ НА ОБА ИМЕНИ: единственный вызывающий (managedObjectKeyFromURL) уже потребовал
// https и настроенный хост, так что строгость экспортированной версии здесь ничего не отнимает, а
// две почти одинаковые функции разбора url в одном пакете разъехались бы молча.
func objectKeyFromURL(rawURL string) (string, error) {
	return ObjectKeyFromStoredURL(rawURL)
}

func (b *Bucket) managedObjectKeyFromURL(rawURL string) (string, error) {
	return ManagedObjectKeyFromURL(b.Config, rawURL)
}

// ManagedObjectKeyFromURL is the HOST-CHECKED key of a media url: https, no userinfo, and a host
// that is this bucket's CDN subdomain or its virtual-hosted origin — anything else is refused.
// Exported for the readers that must turn a url into bytes WITHOUT fetching it (the Gemini chat
// transport inlines pictures, and a url it could not vouch for would be a fetch of our choosing
// on someone else's behalf); the key still passes GetManagedObject's segment gate afterwards.
// A nil config manages no url.
func ManagedObjectKeyFromURL(c *Config, rawURL string) (string, error) {
	if c == nil {
		return "", fmt.Errorf("media url %q: no bucket is configured", rawURL)
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", fmt.Errorf("parse media url %q: %w", rawURL, err)
	}
	if u.Scheme != "https" || u.Host == "" || u.User != nil {
		return "", fmt.Errorf("media url %q is not a managed https url", rawURL)
	}
	cdnHost := configuredURLHost(c.SubdomainEndpoint)
	endpointHost := configuredURLHost(c.S3Endpoint)
	originHost := ""
	if c.S3BucketName != "" && endpointHost != "" {
		originHost = strings.ToLower(c.S3BucketName + "." + endpointHost)
	}
	requestHost := canonicalHost(u.Scheme, u.Host)
	// A read-only host is never ours to change, even when it is also configured as our own host.
	if c.isReadOnlyHost(requestHost) {
		return "", fmt.Errorf("%w: %q", ErrReadOnlyHost, u.Host)
	}
	if requestHost == cdnHost || requestHost == originHost {
		return objectKeyFromURL(rawURL)
	}
	// Path-style origin: `https://<endpoint>/<bucket>/<key>` — what a presigned GET of a private
	// object looks like (the library hands those out). Ours only when the first segment is our bucket.
	if endpointHost != "" && requestHost == endpointHost && c.S3BucketName != "" {
		bucketName, key, ok := strings.Cut(strings.TrimLeft(u.Path, "/"), "/")
		if ok && strings.EqualFold(bucketName, c.S3BucketName) {
			key = strings.Trim(key, "/")
			if key == "" {
				return "", fmt.Errorf("object url %q carries no key", rawURL)
			}
			return key, nil
		}
	}
	return "", fmt.Errorf("media url host %q is not a configured bucket host", u.Host)
}

// ManagedHosts returns the hosts a stored media/pattern url may legitimately point at:
// the CDN subdomain and the bucket's virtual-hosted origin. It is the single definition of
// "our bucket" — write validation (dto) uses it so a pattern row can never carry a foreign
// url, and it is computed here because this package owns the bucket config.
func ManagedHosts(c *Config) []string {
	if c == nil {
		return nil
	}
	out := make([]string, 0, 2)
	if cdn := configuredURLHost(c.SubdomainEndpoint); cdn != "" {
		out = append(out, cdn)
	}
	if endpoint := configuredURLHost(c.S3Endpoint); endpoint != "" && c.S3BucketName != "" {
		out = append(out, strings.ToLower(c.S3BucketName+"."+endpoint))
	}
	return out
}

func configuredURLHost(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return canonicalHost(u.Scheme, u.Host)
}

// canonicalHost is the one spelling of a host for every comparison and every stored host: lower
// case, no trailing dot, no default port (443 for https or no scheme, 80 for http). Without it
// `files.example.com:443` and `files.example.com.` would be three different hosts to the overlap
// check, to the read-only classification and to source_host.
func canonicalHost(scheme, host string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" {
		return ""
	}
	name, port := host, ""
	if h, p, err := net.SplitHostPort(host); err == nil {
		name, port = h, p
	}
	switch {
	case port == "443" && (scheme == "" || strings.EqualFold(scheme, "https")),
		port == "80" && strings.EqualFold(scheme, "http"):
		port = ""
	}
	name = strings.TrimSuffix(name, ".")
	if port == "" {
		if strings.Contains(name, ":") { // IPv6 literal
			return "[" + name + "]"
		}
		return name
	}
	return net.JoinHostPort(name, port)
}

// DeleteObjects best-effort removes the S3 objects behind the given media URLs. Only URLs on the
// configured CDN or bucket-origin host are eligible, and in teams mode only keys of the team in ctx
// (refuseForeignKey: an error, the object is not touched). Empty and duplicate URLs are skipped (a video
// row stores the same URL in all three variant fields). It attempts every distinct key and returns
// the first error, so a transient failure on one object does not skip the others.
func (b *Bucket) DeleteObjects(ctx context.Context, urls ...string) error {
	seen := make(map[string]struct{}, len(urls))
	var firstErr error
	for _, raw := range urls {
		if raw == "" {
			continue
		}
		// A read-only host is refused BEFORE any network call and is not an error: the object is
		// not ours, so the caller goes on (a row can still be removed).
		if u, ok := b.Config.readOnlyURL(raw); ok {
			slog.Default().WarnContext(ctx, "refusing to delete: read-only host",
				slog.String("host", u.Host), slog.String("key", strings.Trim(u.Path, "/")))
			continue
		}
		key, err := b.managedObjectKeyFromURL(raw)
		if err != nil {
			slog.Default().ErrorContext(ctx, "refusing to delete object for unmanaged media url",
				slog.String("url", raw), slog.String("err", err.Error()))
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		if err := b.refuseForeignKey(ctx, key); err != nil {
			slog.Default().ErrorContext(ctx, "refusing to delete another team's object",
				slog.String("key", key), slog.String("err", err.Error()))
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if err := b.removeMetered(ctx, key); err != nil {
			slog.Default().ErrorContext(ctx, "can't remove object from bucket",
				slog.String("key", key), slog.String("err", err.Error()))
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// GetMediaName generates a unique file name based on the current UTC timestamp with millisecond
// precision plus a 4-character random hex suffix to prevent collisions within the same millisecond.
// Format: yyyyMMddHHmmssSSS<4hex>  (21 characters)
func GetMediaName() string {
	ts := time.Now().UTC().Format("20060102150405.000")
	ts = ts[:14] + ts[15:]
	buf := make([]byte, 2)
	rand.Read(buf) //nolint:errcheck // crypto/rand.Read never returns an error on supported platforms
	return ts + hex.EncodeToString(buf)
}
