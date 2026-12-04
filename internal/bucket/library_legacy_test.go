package bucket

import (
	"context"
	"net/url"
	"strings"
	"testing"

	"github.com/jekabolt/grbpwr-manager/internal/tenant"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

func legacyTestConfig() *Config {
	return &Config{
		S3BucketName: "lekalo", S3Endpoint: "fra1.digitaloceanspaces.com", BaseFolder: "lekalo",
		LegacyBucketName: "grbpwr", LegacyBaseFolder: "grbpwr-com",
	}
}

// offlineLegacyBucket: own and legacy clients with a fixed region, so presign makes no network call.
func offlineLegacyBucket(t *testing.T, c *Config) *Bucket {
	t.Helper()
	mk := func(ak string) *minio.Client {
		cli, err := minio.New("fra1.digitaloceanspaces.com", &minio.Options{
			Creds: credentials.NewStaticV4(ak, "secret-not-a-real-key", ""), Secure: true, Region: "fra1",
		})
		if err != nil {
			t.Fatalf("minio.New: %v", err)
		}
		return cli
	}
	b := &Bucket{Client: mk("AKIAOWN"), Config: c}
	b.legacyLibOnce.Do(func() { b.legacyLibCli = mk("AKIALEGACY") })
	return b
}

func TestValidateLegacyLibrary(t *testing.T) {
	ok := legacyTestConfig()
	if err := ValidateLegacyLibrary(ok); err != nil {
		t.Fatalf("valid config refused: %v", err)
	}
	if err := ValidateLegacyLibrary(&Config{S3BucketName: "lekalo", BaseFolder: "lekalo"}); err != nil {
		t.Fatalf("empty legacy config must be today's behaviour: %v", err)
	}
	bad := map[string]func(c *Config){
		"bucket without folder": func(c *Config) { c.LegacyBaseFolder = "" },
		"folder without bucket": func(c *Config) { c.LegacyBucketName = "" },
		"folder is our own":     func(c *Config) { c.LegacyBaseFolder = "/Lekalo/" },
		"bucket is our own":     func(c *Config) { c.LegacyBucketName = "LEKALO" },
		"nested folder":         func(c *Config) { c.LegacyBaseFolder = "a/b" },
		"half credentials":      func(c *Config) { c.LegacyAccessKey = "AK" },
		"endpoint alone": func(c *Config) {
			c.LegacyBucketName, c.LegacyBaseFolder, c.LegacyEndpoint = "", "", "ams3.digitaloceanspaces.com"
		},
	}
	for name, mut := range bad {
		c := legacyTestConfig()
		mut(c)
		if err := ValidateLegacyLibrary(c); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// Same bucket name on ANOTHER endpoint is a different bucket.
	c := legacyTestConfig()
	c.LegacyBucketName, c.LegacyEndpoint = "lekalo", "ams3.digitaloceanspaces.com"
	if err := ValidateLegacyLibrary(c); err != nil {
		t.Errorf("same name on another endpoint refused: %v", err)
	}
}

func TestLibraryReadSourceRoutesByPrefixAndTeam(t *testing.T) {
	team := func(id int64) context.Context { return tenant.With(context.Background(), tenant.Team{ID: id}) }
	cases := []struct {
		name      string
		teamsMode bool
		ctx       context.Context
		key       string
		want      string
	}{
		{"legacy key, single installation", false, context.Background(), "grbpwr-com/files-library/2026/november/a.xlsx", "grbpwr"},
		{"legacy key, team one", true, team(1), "grbpwr-com/files-library/a.xlsx", "grbpwr"},
		{"legacy key, other team", true, team(2), "grbpwr-com/files-library/a.xlsx", "lekalo"},
		{"legacy key, teams mode without team", true, context.Background(), "grbpwr-com/files-library/a.xlsx", "lekalo"},
		{"own key", false, context.Background(), "lekalo/files-library/a.xlsx", "lekalo"},
		{"prefix must be a whole folder", false, context.Background(), "grbpwr-company/files-library/a.xlsx", "lekalo"},
	}
	for _, tc := range cases {
		c := legacyTestConfig()
		c.TeamsMode = tc.teamsMode
		b := offlineLegacyBucket(t, c)
		_, got, err := b.libraryReadSource(tc.ctx, tc.key)
		if err != nil || got != tc.want {
			t.Errorf("%s: bucket %q err %v, want %q", tc.name, got, err, tc.want)
		}
	}
	// Not configured: always our bucket, the legacy client is never built.
	b := &Bucket{Config: &Config{S3BucketName: "lekalo", BaseFolder: "lekalo"}}
	if _, got, _ := b.libraryReadSource(context.Background(), "grbpwr-com/files-library/a.xlsx"); got != "lekalo" {
		t.Errorf("unconfigured: bucket %q", got)
	}
}

func presignedBucket(t *testing.T, raw string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse %q: %v", raw, err)
	}
	if h, _, ok := strings.Cut(u.Host, "."); ok && h != "fra1" {
		return h // virtual-hosted style
	}
	return strings.SplitN(strings.Trim(u.Path, "/"), "/", 2)[0]
}

func TestLibraryPresignUsesLegacyBucketForLegacyKeysOnly(t *testing.T) {
	b := offlineLegacyBucket(t, legacyTestConfig())
	ctx := context.Background()
	for _, tc := range []struct{ key, want string }{
		{"grbpwr-com/files-library/2026/november/a.xlsx", "grbpwr"},
		{"grbpwr-com/files-library/previews/a.webp", "grbpwr"},
		{"lekalo/files-library/2026/december/b.pdf", "lekalo"},
	} {
		u, _, err := b.PresignLibraryObject(ctx, tc.key, true, "файл.xlsx")
		if err != nil {
			t.Fatalf("presign %s: %v", tc.key, err)
		}
		if got := presignedBucket(t, u); got != tc.want {
			t.Errorf("presign %s: bucket %q, want %q (%s)", tc.key, got, tc.want, u)
		}
		if tc.want == "grbpwr" && !strings.Contains(u, "AKIALEGACY") {
			t.Errorf("presign %s not signed by the legacy client: %s", tc.key, u)
		}
		su, _, err := b.PresignLibraryObjectShortLived(ctx, tc.key, false, "")
		if err != nil {
			t.Fatalf("short-lived presign %s: %v", tc.key, err)
		}
		if got := presignedBucket(t, su); got != tc.want {
			t.Errorf("short-lived presign %s: bucket %q, want %q", tc.key, got, tc.want)
		}
	}
	// A pattern object under the legacy folder is NOT rerouted: only library reads are.
	u, _, err := b.PresignPatternObject(ctx, "grbpwr-com/tech-card-patterns/p.dxf", false, "")
	if err != nil {
		t.Fatalf("pattern presign: %v", err)
	}
	if got := presignedBucket(t, u); got != "lekalo" {
		t.Errorf("pattern presign rerouted to %q", got)
	}
}

func TestLegacyConfigSecretsRedacted(t *testing.T) {
	c := legacyTestConfig()
	c.LegacyAccessKey, c.LegacySecretAccessKey = "LEGACYAK", "LEGACYSK"
	s := c.String()
	if strings.Contains(s, "LEGACYAK") || strings.Contains(s, "LEGACYSK") {
		t.Fatalf("legacy credentials leak: %s", s)
	}
}
