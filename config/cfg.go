package config

import (
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/jekabolt/grbpwr-manager/internal/acctposting"
	"github.com/jekabolt/grbpwr-manager/internal/aftership"
	"github.com/jekabolt/grbpwr-manager/internal/aiprov/reconcile"
	bq "github.com/jekabolt/grbpwr-manager/internal/analytics/bigquery"
	"github.com/jekabolt/grbpwr-manager/internal/analytics/ga4"
	"github.com/jekabolt/grbpwr-manager/internal/analytics/ga4mp"
	"github.com/jekabolt/grbpwr-manager/internal/analytics/ga4sync"
	httpapi "github.com/jekabolt/grbpwr-manager/internal/api/http"
	"github.com/jekabolt/grbpwr-manager/internal/apisrv/auth"
	"github.com/jekabolt/grbpwr-manager/internal/bucket"
	"github.com/jekabolt/grbpwr-manager/internal/campaigndispatch"
	"github.com/jekabolt/grbpwr-manager/internal/deliverysync"
	"github.com/jekabolt/grbpwr-manager/internal/designgen"
	"github.com/jekabolt/grbpwr-manager/internal/fal"
	"github.com/jekabolt/grbpwr-manager/internal/fxsync"
	"github.com/jekabolt/grbpwr-manager/internal/mail"
	"github.com/jekabolt/grbpwr-manager/internal/marketingaggregate"
	"github.com/jekabolt/grbpwr-manager/internal/middleware"
	"github.com/jekabolt/grbpwr-manager/internal/observability"
	"github.com/jekabolt/grbpwr-manager/internal/openrouter"
	"github.com/jekabolt/grbpwr-manager/internal/opexmaterialize"
	"github.com/jekabolt/grbpwr-manager/internal/ordercleanup"
	"github.com/jekabolt/grbpwr-manager/internal/orimages"
	"github.com/jekabolt/grbpwr-manager/internal/payment/stripe"
	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
	"github.com/jekabolt/grbpwr-manager/internal/revalidation"
	"github.com/jekabolt/grbpwr-manager/internal/shippinglabel"
	"github.com/jekabolt/grbpwr-manager/internal/shop"
	"github.com/jekabolt/grbpwr-manager/internal/shoppay"
	"github.com/jekabolt/grbpwr-manager/internal/store"
	"github.com/jekabolt/grbpwr-manager/internal/store/tenantdb"
	"github.com/jekabolt/grbpwr-manager/internal/storefront"
	"github.com/jekabolt/grbpwr-manager/internal/storefrontcleanup"
	"github.com/jekabolt/grbpwr-manager/internal/stripereconcile"
	"github.com/jekabolt/grbpwr-manager/internal/taskarchive"
	"github.com/jekabolt/grbpwr-manager/internal/taskremind"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
	"github.com/jekabolt/grbpwr-manager/internal/tiermanagement"
	"github.com/jekabolt/grbpwr-manager/log"
	"github.com/spf13/viper"
)

// RatesConfig holds base currency (no exchange rates - metrics use product_price).
type RatesConfig struct {
	BaseCurrency string `mapstructure:"base_currency"`
}

// PatternProjectConfig controls retention of opaque Lekalo project revisions.
type PatternProjectConfig struct {
	RevisionLimit int `mapstructure:"revision_limit"`
}

// JPKConfig holds the Polish taxpayer identity written into the JPK_V7M header (Naglowek + Podmiot1).
// These are legal-registry values with no source in the application, so they are operator-supplied via
// env (JPK_*) or a config file. An empty NIP disables the JPK_V7M export — it cannot emit a schema-valid
// file without a taxpayer. NazwaSystemu is stamped by the generator; nothing secret lives here.
type JPKConfig struct {
	NIP       string `mapstructure:"nip"`        // 10-digit taxpayer NIP (Podmiot1/OsobaNiefizyczna/NIP)
	FullName  string `mapstructure:"full_name"`  // full legal name (Podmiot1/OsobaNiefizyczna/PelnaNazwa)
	Email     string `mapstructure:"email"`      // contact email (Podmiot1/OsobaNiefizyczna/Email)
	Phone     string `mapstructure:"phone"`      // contact phone, optional (Podmiot1/OsobaNiefizyczna/Telefon)
	TaxOffice string `mapstructure:"tax_office"` // 4-digit destination tax-office code (Naglowek/KodUrzedu)
}

// SecurityConfig holds request-handling security settings.
type SecurityConfig struct {
	// TrustProxyHops is the number of trusted reverse-proxy hops in front of the
	// service. Client-IP extraction (used for rate limiting and login
	// throttling) takes the X-Forwarded-For entry this many hops from the right,
	// i.e. the first IP a trusted proxy did not let the client forge. A
	// non-positive value falls back to the secure default of one hop, which
	// matches DigitalOcean App Platform's single edge proxy.
	TrustProxyHops int `mapstructure:"trust_proxy_hops"`
	// HeroEmbedAllowedHosts is a comma-separated allowlist of hosts permitted as
	// hero EMBED iframe sources (e.g. "www.youtube.com,player.vimeo.com"). Empty
	// means any https host is accepted (scheme/format validation still applies).
	HeroEmbedAllowedHosts string `mapstructure:"hero_embed_allowed_hosts"`
}

// defaultTrustProxyHops is the secure default applied when trust_proxy_hops is
// unset: one trusted edge proxy, as on DigitalOcean App Platform. An explicit 0
// (SECURITY_TRUST_PROXY_HOPS=0) is no proxy, for a local run.
const defaultTrustProxyHops = 1

// Config represents the global configuration for the service.
type Config struct {
	DB                store.Config             `mapstructure:"mysql"`
	Logger            log.Config               `mapstructure:"logger"`
	HTTP              httpapi.Config           `mapstructure:"http"`
	Auth              auth.Config              `mapstructure:"auth"`
	StorefrontAuth    storefront.Config        `mapstructure:"storefront_auth"`
	Bucket            bucket.Config            `mapstructure:"bucket"`
	Mailer            mail.Config              `mapstructure:"mailer"`
	CampaignDispatch  campaigndispatch.Config  `mapstructure:"campaign_dispatch"`
	OrderCleanup      ordercleanup.Config      `mapstructure:"order_cleanup"`
	DeliverySync      deliverysync.Config      `mapstructure:"delivery_sync"`
	AfterShip         aftership.Config         `mapstructure:"aftership"`
	ShippingLabel     shippinglabel.Config     `mapstructure:"shipping_label"`
	StorefrontCleanup storefrontcleanup.Config `mapstructure:"storefront_cleanup"`
	TaskAutoArchive   taskarchive.Config       `mapstructure:"task_auto_archive"`
	// TaskRemind: task digest and due-tomorrow letters through the platform outbox (off by default).
	TaskRemind         taskremind.Config         `mapstructure:"task_remind"`
	TierManagement     tiermanagement.Config     `mapstructure:"tier_management"`
	MarketingAggregate marketingaggregate.Config `mapstructure:"marketing_aggregate"`
	OpexMaterialize    opexmaterialize.Config    `mapstructure:"opex_materialize"`
	Accounting         acctposting.Config        `mapstructure:"accounting"`
	StripeReconcile    stripereconcile.Config    `mapstructure:"stripe_reconcile"`
	FxSync             fxsync.Config             `mapstructure:"fx_sync"`
	AIReconcile        reconcile.Config          `mapstructure:"ai_reconcile"`
	Rates              RatesConfig               `mapstructure:"rates"`
	PatternProjects    PatternProjectConfig      `mapstructure:"pattern_projects"`
	Security           SecurityConfig            `mapstructure:"security"`
	JPK                JPKConfig                 `mapstructure:"jpk"`
	StripePayment      stripe.Config             `mapstructure:"stripe_payment"`
	StripePaymentTest  stripe.Config             `mapstructure:"stripe_payment_test"`
	ShopStripe         shoppay.Config            `mapstructure:"shop_stripe"` // team shops' Stripe (X18-L3); unset = no team payments
	Revalidation       revalidation.Config       `mapstructure:"revalidation"`
	GA4                ga4.Config                `mapstructure:"ga4"`
	GA4MP              ga4mp.Config              `mapstructure:"ga4mp"`
	GA4Sync            ga4sync.Config            `mapstructure:"ga4_sync"`
	BigQuery           bq.Config                 `mapstructure:"bigquery"`
	OpenRouter         openrouter.Config         `mapstructure:"openrouter"`
	// OpenRouterImages is the SECOND OpenRouter client: the image endpoint. It is a separate
	// section rather than more fields on OpenRouter because the two are different endpoints with
	// different catalogues, different timeouts and a response ceiling that differs by an order of
	// magnitude — see internal/orimages.
	OpenRouterImages orimages.Config `mapstructure:"openrouter_images"`
	// Fal is the 3D transport the owner named (the only one since 2026-09-29: the direct Meshy
	// provider left, fal hosts Meshy's models): multi-view-to-3d reached through fal.ai's queue
	// (hitem3d at first; `meshy/v7/multi-image-to-3d` since the owner asked for the better
	// reconstruction — see fal.DefaultModel3D). OpenRouter has no 3D modality, so this is the one
	// place the feature departs from "everything through OpenRouter" (P-5).
	Fal fal.Config `mapstructure:"fal"`
	// DesignGen is the generation WORKER — the thing that actually claims a paid run and calls a
	// provider. It is inert unless DESIGN_GENERATION_ENABLED is set (precedent: ACCOUNTING_ENABLED),
	// and that is deliberate: prod stands at migration 0339 and has no DESIGN band at all, so the
	// binary must be able to carry this code without running it. See internal/designgen.
	DesignGen    designgen.Config   `mapstructure:"design_generation"`
	PatternToken PatternTokenConfig `mapstructure:"pattern_token"`
	// AI is the provider-neutral AI layer (internal/aiprov): today only the master key that seals
	// provider keys stored in the database. See AIConfig.
	AI AIConfig `mapstructure:"ai"`
	// Sentry is error reporting (internal/observability): SENTRY_DSN unset = off, nothing is sent.
	// SENTRY_ENVIRONMENT defaults to "beta" in code; the prod app sets it to "prod".
	Sentry observability.Config `mapstructure:"sentry"`
	// Platform is teams mode (lekalo.studio): PLATFORM_MYSQL_DSN empty = off, the binary behaves as
	// the single-tenant one. See Platform.
	Platform Platform `mapstructure:"platform"`
	// ShopDomains is the Vercel project of the multi-shop storefront (X18-L5): teams' own domains are
	// attached there. VERCEL_TOKEN or VERCEL_PROJECT_ID empty = a fake provider that talks to nobody.
	ShopDomains shop.VercelConfig `mapstructure:"shop_domains"`
}

// Platform is the teams section (02-DESIGN §14). It is platformstore.Config itself: the API
// servers take it in SetPlatform, and they cannot import this package (it imports them).
type Platform = platformstore.Config

// defaultStorefrontTeamID: the public storefront reads team #1 (grbpwr) unless told otherwise.
const defaultStorefrontTeamID = 1

// resolveTenant fills team #1's database from MYSQL_DSN when TENANT_TEAM1_DB is unset, refuses a
// TENANT_TEAM1_DB that is not the MYSQL_DSN database (the shared pool starts every connection on
// the DSN database, so they must be the same), and sets the store's routing options.
func (c *Config) resolveTenant() error {
	if err := c.resolveStorefront(); err != nil {
		return err
	}
	if c.Platform.Enabled() {
		profile, err := platformstore.ParseTeam1Profile(c.Platform.Team1Profile)
		if err != nil {
			return err
		}
		c.Platform.Team1Profile = profile
	}
	if c.DB.DSN == "" {
		return nil
	}
	// Not mysql.ParseDSN: it refuses tls=custom until store.New registers that name.
	dbName, err := store.DSNDatabase(c.DB.DSN)
	if err != nil {
		return fmt.Errorf("mysql.dsn: %w", err)
	}
	switch {
	case c.Platform.Team1DB == "":
		c.Platform.Team1DB = dbName
	case c.Platform.Team1DB != dbName:
		return fmt.Errorf("TENANT_TEAM1_DB %q is not the MYSQL_DSN database %q", c.Platform.Team1DB, dbName)
	}
	c.DB.Tenant = tenantdb.Options{
		Team1:    tenant.TeamOne(c.Platform.Team1DB),
		Strict:   c.Platform.Enabled(),
		DBPrefix: c.Platform.DBPrefix,
	}
	return nil
}

// storefrontNone is the TENANT_STOREFRONT_TEAM_ID value of an installation without a shop.
const storefrontNone = "none"

// resolveStorefront turns TENANT_STOREFRONT_TEAM_ID into Platform.StorefrontTeamID /
// Platform.StorefrontNone.
//
// Teams mode off: unset or 0 = team #1 and any other integer is kept, as before; "none" refuses
// boot (an installation without teams mode is grbpwr, which has a shop). Teams mode on: a positive
// id, or "none" (any case) = no storefront team (no legacy grbpwr shop, no env Stripe), which also
// refuses boot while any of the storefront team's switches or secrets is set (noShopConflicts).
// Team shops (by their host, with their own Stripe) still run under none.
func (c *Config) resolveStorefront() error {
	p := &c.Platform
	raw := strings.TrimSpace(p.StorefrontTeam)
	p.StorefrontNone = false
	if strings.EqualFold(raw, storefrontNone) {
		if !p.Enabled() {
			return errors.New("TENANT_STOREFRONT_TEAM_ID=none needs teams mode (PLATFORM_MYSQL_DSN); without it the storefront is team #1 — unset TENANT_STOREFRONT_TEAM_ID")
		}
		p.StorefrontNone = true
		p.StorefrontTeamID = 0
		if bad := c.noShopConflicts(); len(bad) > 0 {
			return fmt.Errorf("TENANT_STOREFRONT_TEAM_ID=none (no shop) but shop settings are on: %s", strings.Join(bad, "; "))
		}
		return nil
	}
	var id int64
	if raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return fmt.Errorf("TENANT_STOREFRONT_TEAM_ID %q: want a positive team id or none", p.StorefrontTeam)
		}
		id = n
	}
	if id == 0 {
		id = defaultStorefrontTeamID
	}
	if id < 0 && p.Enabled() {
		return fmt.Errorf("TENANT_STOREFRONT_TEAM_ID %q: want a positive team id or none", p.StorefrontTeam)
	}
	p.StorefrontTeamID = id
	return nil
}

// noShopConflicts names every shop switch and shop secret that is set, by its env variable. The four
// switches that default to true say so: on a no-shop installation they must be set to false.
func (c *Config) noShopConflicts() []string {
	var bad []string
	defaultOn := func(on bool, env string) {
		if on {
			bad = append(bad, env+" (defaults to true when unset: set "+env+"=false)")
		}
	}
	set := func(on bool, env string) {
		if on {
			bad = append(bad, env)
		}
	}
	str := func(v, env string) { set(strings.TrimSpace(v) != "", env) }

	defaultOn(c.StripePayment.Enabled, "STRIPE_PAYMENT_ENABLED")
	defaultOn(c.StripePaymentTest.Enabled, "STRIPE_PAYMENT_TEST_ENABLED")
	defaultOn(c.StripeReconcile.Enabled, "STRIPE_RECONCILE_ENABLED")
	defaultOn(c.DeliverySync.Enabled, "DELIVERY_SYNC_ENABLED")
	set(c.GA4.Enabled, "GA4_ENABLED")
	set(c.GA4MP.Enabled, "GA4MP_ENABLED")
	str(c.BigQuery.ProjectID, "BIGQUERY_PROJECT_ID")
	str(c.BigQuery.DatasetID, "BIGQUERY_DATASET_ID")
	set(c.Accounting.Enabled, "ACCOUNTING_ENABLED")

	str(c.StripePayment.SecretKey, "STRIPE_PAYMENT_SECRET_KEY")
	str(c.StripePayment.PubKey, "STRIPE_PAYMENT_PUB_KEY")
	str(c.StripePayment.WebhookSecret, "STRIPE_PAYMENT_WEBHOOK_SECRET")
	str(c.StripePaymentTest.SecretKey, "STRIPE_PAYMENT_TEST_SECRET_KEY")
	str(c.StripePaymentTest.PubKey, "STRIPE_PAYMENT_TEST_PUB_KEY")
	str(c.StripePaymentTest.WebhookSecret, "STRIPE_PAYMENT_TEST_WEBHOOK_SECRET")
	str(c.AfterShip.APIKey, "AFTERSHIP_API_KEY")
	str(c.AfterShip.WebhookSecret, "AFTERSHIP_WEBHOOK_SECRET")
	str(c.ShippingLabel.PublicKey, "SENDCLOUD_PUBLIC_KEY")
	str(c.ShippingLabel.SecretKey, "SENDCLOUD_SECRET_KEY")
	str(c.GA4.CredentialsJSON, "GA4_CREDENTIALS_JSON")
	str(c.GA4MP.APISecret, "GA4MP_API_SECRET")
	str(c.BigQuery.CredentialsJSON, "BIGQUERY_CREDENTIALS_JSON")
	str(c.Mailer.WebhookSecret, "MAILER_WEBHOOK_SECRET")
	return bad
}

// AIConfig configures internal/aiprov.
//
// KeysMasterKey (AI_KEYS_MASTER_KEY) is the AES-256 master key of internal/aiprov/keyring: 32 random
// bytes in standard base64 (`openssl rand -base64 32`), DIFFERENT per environment. It never reaches
// the database — only the ciphertext of each provider key does, so a dump of ai_provider is not a
// list of working keys. Empty is a valid state: keys stored in the admin panel cannot be written or
// read and every provider runs on its env variable exactly as before. ⚠ Changing it makes every
// stored key unreadable (the panel then asks for them again); it is not a rotation mechanism.
type AIConfig struct {
	KeysMasterKey string `mapstructure:"keys_master_key"`
}

// String renders the config with the master key redacted, so an accidental %v / %+v / %s of it —
// in a log line, an error, or a test print — cannot leak it. Empty stays visibly empty: whether the
// key is set at all is diagnostic.
func (c AIConfig) String() string {
	key := ""
	if strings.TrimSpace(c.KeysMasterKey) != "" {
		key = "***REDACTED***"
	}
	return fmt.Sprintf("config.AIConfig{KeysMasterKey:%s}", key)
}

// PatternTokenConfig configures the tokenized pattern read path (/api/p/{token}) that
// serves private выкройка objects. The pepper is the HMAC key behind every minted token;
// the public base url is the externally reachable origin of THIS backend, prefixed onto
// minted view/download urls and printed QR codes.
type PatternTokenConfig struct {
	Pepper        string `mapstructure:"pepper"`
	PublicBaseURL string `mapstructure:"public_base_url"`
}

// LoadConfig loads the configuration from a file and/or environment variables.
// Environment variables take precedence over config file values.
// Env var names are the explicit allowlist in bindEnvVars (e.g. MYSQL_DSN,
// AUTH_JWT_SECRET), matching the flat names used in .do/app.yaml.
//
// This is the loader for anything that SERVES. Read-only command-line reports
// should use LoadConfigForReadOnlyTooling.
func LoadConfig(cfgFile string) (*Config, error) {
	return loadConfig(cfgFile, (*Config).Validate)
}

// LoadConfigForReadOnlyTooling loads the same configuration for read-only
// command-line reports, and differs from LoadConfig only in what it insists on:
// the database DSN, and nothing else.
//
// The other settings LoadConfig requires are serving secrets. The JWT signing
// key and the pattern-token pepper are required there because auth.New and
// patternaccess fail closed on an empty key: a running API with either unset
// would accept forged admin tokens or mint forgeable capability urls. A report
// opens the database, reads and prints; it never issues or verifies a token, so
// demanding those values makes nothing safer. It only forces whoever runs the
// report to paste production serving secrets into a shell, which is strictly
// worse than not asking for them.
func LoadConfigForReadOnlyTooling(cfgFile string) (*Config, error) {
	return loadConfig(cfgFile, (*Config).ValidateForReadOnlyTooling)
}

func loadConfig(cfgFile string, validate func(*Config) error) (*Config, error) {
	viper.SetConfigType("toml")
	viper.SetDefault("http.block_local_origin_writes", true)
	// These integrations predate explicit kill switches and therefore default on.
	// Environment templates can disable them without changing existing/prod behavior.
	viper.SetDefault("delivery_sync.enabled", true)
	viper.SetDefault("task_remind.digest_hour", 8)
	viper.SetDefault("task_remind.due_hour", 15)
	viper.SetDefault("task_remind.timezone", "Europe/Warsaw")
	viper.SetDefault("stripe_reconcile.enabled", true)
	viper.SetDefault("stripe_payment.enabled", true)
	viper.SetDefault("stripe_payment_test.enabled", true)
	viper.SetDefault("pattern_projects.revision_limit", 50)
	reconcileDefaults := reconcile.DefaultConfig()
	viper.SetDefault("ai_reconcile.enabled", reconcileDefaults.Enabled)
	viper.SetDefault("ai_reconcile.interval", reconcileDefaults.Interval)

	// bindEnvVars is the single source of truth for env-var names. viper.AutomaticEnv
	// plus a "."->"__" key replacer previously ALSO exposed a second double-underscore
	// spelling for every key (e.g. MYSQL__DSN beside MYSQL_DSN) that overrode TOML and
	// was not in the allowlist — a silent footgun. Every key the app consumes is bound
	// explicitly below, so AutomaticEnv is intentionally not used.
	bindEnvVars()

	// Try to read config file (optional - can work with env vars only)
	if cfgFile != "" {
		viper.SetConfigFile(cfgFile)
		if err := viper.ReadInConfig(); err != nil {
			// If config file doesn't exist, continue with env vars only
			if !os.IsNotExist(err) {
				return nil, fmt.Errorf("failed to read config file: %v", err)
			}
		}
	} else {
		viper.SetConfigName("config")
		viper.AddConfigPath("./config")
		viper.AddConfigPath("$HOME/config/grbpwr-products-manager")
		viper.AddConfigPath("/etc/grbpwr-products-manager")
		// Try to read config, but don't fail if it doesn't exist
		_ = viper.ReadInConfig()
	}

	var config Config
	if err := viper.Unmarshal(&config); err != nil {
		return nil, fmt.Errorf("failed to unmarshal config into struct: %v", err)
	}
	// viper skips an empty env var and falls through to the config file; for these two an explicitly
	// empty variable means the built-in default (approval on, terms 2026-11), not the file's value.
	if v, ok := os.LookupEnv("PLATFORM_SIGNUP_APPROVAL"); ok && strings.TrimSpace(v) == "" {
		config.Platform.SignupApproval = ""
	}
	if v, ok := os.LookupEnv("PLATFORM_TERMS_VERSION"); ok && strings.TrimSpace(v) == "" {
		config.Platform.TermsVersion = ""
	}

	// Handle MySQL DSN construction from individual env vars if DSN is not set
	// Supports both MYSQL_* env vars and DigitalOcean's db.* env vars
	if config.DB.DSN == "" {
		var mysqlHost, mysqlPort, mysqlUser, mysqlPassword, mysqlDatabase string

		// Check for DigitalOcean's db.* env vars first
		if dbHost := os.Getenv("db.HOSTNAME"); dbHost != "" {
			mysqlHost = dbHost
			mysqlPort = os.Getenv("db.PORT")
			mysqlUser = os.Getenv("db.USERNAME")
			mysqlPassword = os.Getenv("db.PASSWORD")
			mysqlDatabase = os.Getenv("db.DATABASE")
		} else {
			// Fall back to MYSQL_* env vars
			mysqlHost = os.Getenv("MYSQL_HOST")
			mysqlPort = os.Getenv("MYSQL_PORT")
			mysqlUser = os.Getenv("MYSQL_USER")
			mysqlPassword = os.Getenv("MYSQL_PASSWORD")
			mysqlDatabase = os.Getenv("MYSQL_DATABASE")
		}

		if mysqlHost != "" {
			if mysqlPort == "" {
				mysqlPort = "3306"
			}
			if mysqlUser != "" && mysqlPassword != "" && mysqlDatabase != "" {
				// Construct DSN for DO managed database (with TLS)
				// Add connection validation and timeout parameters to prevent stale connections
				config.DB.DSN = fmt.Sprintf("%s:%s@tcp(%s:%s)/%s?charset=utf8&parseTime=true&tls=custom&timeout=10s&readTimeout=30s&writeTimeout=30s",
					mysqlUser, mysqlPassword, mysqlHost, mysqlPort, mysqlDatabase)
			}
		}
	}

	// Apply safe connection-pool defaults when unset. The managed MySQL cluster
	// has a shared max_connections=76 across prod, beta and admin, so the prod
	// ceiling stays well under that (15 + beta + admin < 76). SERIALIZABLE
	// transactions plus background workers each hold connections, so too low a
	// ceiling (was 5) risks pool starvation.
	if config.DB.MaxOpenConnections <= 0 {
		config.DB.MaxOpenConnections = defaultMaxOpenConnections
	}
	if config.DB.MaxIdleConnections <= 0 {
		config.DB.MaxIdleConnections = defaultMaxIdleConnections
	}

	// Apply a secure default for trusted proxy hops when unset, then configure
	// the client-IP middleware. This keeps X-Forwarded-For spoofing protection
	// on by default (left-most/attacker-controlled entries are not trusted).
	// Unset (no variable, an empty one, no file key) is 1, as on DO; an explicit
	// 0 is "no proxy" for a local run; a negative value is 1 too.
	if !viper.IsSet("security.trust_proxy_hops") || config.Security.TrustProxyHops < 0 {
		config.Security.TrustProxyHops = defaultTrustProxyHops
	}
	middleware.SetTrustedProxyHops(config.Security.TrustProxyHops)

	// Fail fast on missing must-have settings so misconfiguration surfaces here
	// with an actionable message, instead of as an opaque DB ping error or a
	// later startup failure deep in a dependency constructor. Skipped under
	// `go test` (detected via the testing framework's registered -test.v flag),
	// where tests intentionally construct minimal env-only configs (no MySQL
	// DSN) to exercise the viper bind/unmarshal path in isolation.
	if err := config.resolveTenant(); err != nil {
		return nil, fmt.Errorf("invalid configuration: %w", err)
	}

	if !runningUnderTest() {
		if err := validate(&config); err != nil {
			return nil, fmt.Errorf("invalid configuration: %w", err)
		}
	}

	return &config, nil
}

// runningUnderTest reports whether the process is a `go test` binary. The test
// framework registers a "test.v" flag in such binaries; ordinary builds do not.
// Used to relax required-config validation for minimal env-only test configs.
func runningUnderTest() bool {
	return flag.Lookup("test.v") != nil
}

// validateDSN checks the database DSN, which every entry point needs. By this
// point the DSN has already been constructed from MYSQL_* / db.* parts when
// possible, so an empty value means neither MYSQL_DSN nor a complete set of
// parts was given. An empty DSN would otherwise let sqlx.Open succeed lazily
// and fail much later as a generic ping error.
func (c *Config) validateDSN() error {
	if c.DB.DSN == "" {
		return fmt.Errorf("mysql.dsn is required: set MYSQL_DSN, or provide the parts " +
			"(MYSQL_HOST, MYSQL_USER, MYSQL_PASSWORD, MYSQL_DATABASE, optional MYSQL_PORT; " +
			"or the DigitalOcean db.HOSTNAME/db.USERNAME/db.PASSWORD/db.DATABASE bindings)")
	}
	return nil
}

// ValidateForReadOnlyTooling checks the one setting a read-only report cannot
// do without. The serving secrets Validate insists on are deliberately absent
// here — see LoadConfigForReadOnlyTooling for why requiring them would move
// production keys into a shell without protecting anything.
//
// It reuses Validate's DSN wording rather than restating it: the two loaders
// must fail the same way on the same missing value, and a second copy of that
// message would be the thing that drifts.
func (c *Config) ValidateForReadOnlyTooling() error {
	return c.validateDSN()
}

// Validate checks that genuinely-required configuration is present. It only
// fails on settings the app needs in every environment; optional, env-gated
// features (analytics GA4/BigQuery behind enabled flags, mail, bucket, stripe,
// revalidation) are intentionally not enforced here and are validated by their
// own constructors when actually used.
func (c *Config) Validate() error {
	if err := c.validateDSN(); err != nil {
		return err
	}

	// Auth JWT secret is required: auth.New fails closed on an empty HS256 secret
	// because it would validate any token signed with an empty key (admin token
	// forgery). Validate it here too for a clearer, earlier message.
	if c.Auth.JWTSecret == "" {
		return fmt.Errorf("auth.jwt_secret is required: set AUTH_JWT_SECRET")
	}

	// Pattern token pepper is required: patternaccess fails closed on an empty HMAC key
	// (every capability url would be forgeable). Same early-message rationale as the JWT
	// secret. The public base url rides along because minted urls are useless without it.
	if strings.TrimSpace(c.PatternToken.Pepper) == "" {
		return fmt.Errorf("pattern_token.pepper is required: set PATTERN_TOKEN_PEPPER")
	}
	if strings.TrimSpace(c.PatternToken.PublicBaseURL) == "" {
		return fmt.Errorf("pattern_token.public_base_url is required: set PATTERN_TOKEN_PUBLIC_BASE_URL " +
			"to this backend's external origin, e.g. https://backend.grbpwr.com")
	}
	// Shape matters, not just presence: this value is CONCATENATED into every minted url,
	// including the ones printed as QR codes on paper tech packs. A scheme-less or
	// path-carrying value yields links that are broken permanently and in ink.
	if u, err := url.Parse(strings.TrimRight(strings.TrimSpace(c.PatternToken.PublicBaseURL), "/")); err != nil ||
		u.Scheme != "https" || u.Host == "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return fmt.Errorf("pattern_token.public_base_url must be an absolute https origin with no path, "+
			"e.g. https://backend.grbpwr.com (got %q)", c.PatternToken.PublicBaseURL)
	}

	// Accounting posting worker: when enabled, its cutover date must parse and not be in the future
	// (a misconfigured start date would either post pre-cutover history or nothing at all).
	if err := c.Accounting.Validate(); err != nil {
		return fmt.Errorf("invalid accounting configuration: %w", err)
	}

	// Read-only file hosts (lane B8): a read-only host that is also one of our writable hosts, or a
	// read-only bucket that is our write bucket, would let uploads land in the other installation's
	// storage. Both variables are optional; unset = nothing is checked.
	if err := bucket.ValidateLegacyLibrary(&c.Bucket); err != nil {
		return err
	}
	if err := bucket.ValidateReadOnly(&c.Bucket); err != nil {
		return err
	}

	return nil
}

// Connection-pool defaults applied when the corresponding config value is unset.
// Kept under the shared managed-MySQL cap of 76 connections (prod + beta + admin).
const (
	defaultMaxOpenConnections = 15
	defaultMaxIdleConnections = 5
)

// bindEnvVars binds environment variables to config keys
// This allows using both nested keys (MYSQL__DSN) and flat keys (MYSQL_DSN)
func bindEnvVars() {
	// Security. TRUST_PROXY_HOPS is kept as a compatibility alias in this single bind
	// rather than a second BindEnv call below.
	viper.BindEnv("security.trust_proxy_hops", "SECURITY_TRUST_PROXY_HOPS", "TRUST_PROXY_HOPS")
	viper.BindEnv("security.hero_embed_allowed_hosts", "SECURITY_HERO_EMBED_ALLOWED_HOSTS", "HERO_EMBED_ALLOWED_HOSTS")

	// Teams mode (lekalo.studio), 02-DESIGN §14. PLATFORM_MYSQL_DSN empty = off.
	viper.BindEnv("platform.dsn", "PLATFORM_MYSQL_DSN")
	viper.BindEnv("platform.base_domain", "PLATFORM_BASE_DOMAIN")
	viper.BindEnv("platform.legacy_admin_origins", "PLATFORM_LEGACY_ADMIN_ORIGINS")
	viper.BindEnv("platform.operator_emails", "PLATFORM_OPERATOR_EMAILS")
	viper.BindEnv("platform.mail_from", "PLATFORM_MAIL_FROM")
	viper.BindEnv("platform.mailer_enabled", "PLATFORM_MAILER_ENABLED")
	viper.BindEnv("platform.token_pepper", "PLATFORM_TOKEN_PEPPER")
	viper.BindEnv("platform.db_prefix", "TENANT_DB_PREFIX")
	viper.BindEnv("platform.team1_db", "TENANT_TEAM1_DB")
	viper.BindEnv("platform.storefront_team_id", "TENANT_STOREFRONT_TEAM_ID")
	_ = viper.BindEnv("platform.storefront_hosts", "TENANT_STOREFRONT_HOSTS")
	viper.BindEnv("platform.shop_zone", "PLATFORM_SHOP_ZONE")
	viper.BindEnv("platform.team1_profile", "TENANT_TEAM1_PROFILE")
	viper.BindEnv("platform.spares", "TENANT_SPARES")
	viper.BindEnv("platform.provision_per_hour", "TENANT_PROVISION_PER_HOUR")
	viper.BindEnv("platform.allowed_origin_regex", "HTTP_ALLOWED_ORIGIN_REGEX")
	viper.BindEnv("platform.signup_approval", "PLATFORM_SIGNUP_APPROVAL")
	viper.BindEnv("platform.operator_second_step", "PLATFORM_OPERATOR_SECOND_STEP")
	viper.BindEnv("platform.storage_cap_gb", "TEAM_STORAGE_CAP_GB")
	_ = viper.BindEnv("platform.ai_cap_usd", "TEAM_AI_CAP_USD")
	viper.BindEnv("platform.purge_mode", "PLATFORM_PURGE_MODE")
	viper.BindEnv("platform.terms_version", "PLATFORM_TERMS_VERSION")
	// X6: platform mail key and delivery events, sign-up abuse limits (all optional).
	viper.BindEnv("platform.resend_api_key", "PLATFORM_RESEND_API_KEY")
	viper.BindEnv("platform.mail_webhook_secret", "PLATFORM_MAIL_WEBHOOK_SECRET")
	// X18-L7: the team shops' letters over their own Resend account (both optional).
	viper.BindEnv("platform.shop_resend_api_key", "PLATFORM_SHOP_RESEND_API_KEY")
	viper.BindEnv("platform.shop_mail_webhook_secret", "PLATFORM_SHOP_MAIL_WEBHOOK_SECRET")
	viper.BindEnv("platform.shop_mail_enabled", "PLATFORM_SHOP_MAIL_ENABLED")
	viper.BindEnv("platform.signup_bot_check", "PLATFORM_SIGNUP_BOT_CHECK")
	viper.BindEnv("platform.signup_pow_max", "PLATFORM_SIGNUP_POW_MAX")
	viper.BindEnv("platform.signup_min_submit", "PLATFORM_SIGNUP_MIN_SUBMIT")
	viper.BindEnv("platform.signup_mx_check", "PLATFORM_SIGNUP_MX_CHECK")
	viper.BindEnv("platform.signup_blocked_domains", "PLATFORM_SIGNUP_BLOCKED_DOMAINS")
	viper.BindEnv("platform.signup_letters_per_hour", "PLATFORM_SIGNUP_LETTERS_PER_HOUR")
	viper.BindEnv("platform.signup_max_bounce_pct", "PLATFORM_SIGNUP_MAX_BOUNCE_PCT")
	viper.BindEnv("platform.signup_bounce_min_sample", "PLATFORM_SIGNUP_BOUNCE_MIN_SAMPLE")
	viper.BindEnv("platform.signup_per_domain_hour", "PLATFORM_SIGNUP_PER_DOMAIN_HOUR")
	viper.BindEnv("platform.signup_bot_check_on_alert", "PLATFORM_SIGNUP_BOT_CHECK_ON_ALERT")
	viper.BindEnv("platform.invite_letters_per_team_hour", "PLATFORM_INVITE_LETTERS_PER_TEAM_HOUR")
	viper.BindEnv("platform.invite_letters_per_team_day", "PLATFORM_INVITE_LETTERS_PER_TEAM_DAY")
	viper.BindEnv("platform.mail_suppress_bounce_days", "PLATFORM_MAIL_SUPPRESS_BOUNCE_DAYS")
	viper.BindEnv("platform.mail_suppress_complaint_days", "PLATFORM_MAIL_SUPPRESS_COMPLAINT_DAYS")
	// Sign in with Google / Apple (teams O). Optional, parsed only; none set = no provider buttons.
	viper.BindEnv("platform.oauth.google_client_id", "OAUTH_GOOGLE_CLIENT_ID")
	viper.BindEnv("platform.oauth.google_client_secret", "OAUTH_GOOGLE_CLIENT_SECRET")
	viper.BindEnv("platform.oauth.apple_enabled", "OAUTH_APPLE_ENABLED")
	viper.BindEnv("platform.oauth.apple_services_id", "OAUTH_APPLE_SERVICES_ID")
	viper.BindEnv("platform.oauth.apple_team_id", "OAUTH_APPLE_TEAM_ID")
	viper.BindEnv("platform.oauth.apple_key_id", "OAUTH_APPLE_KEY_ID")
	viper.BindEnv("platform.oauth.apple_private_key", "OAUTH_APPLE_PRIVATE_KEY")
	viper.BindEnv("platform.oauth.callback_base", "OAUTH_CALLBACK_BASE")

	// MySQL
	viper.BindEnv("mysql.dsn", "MYSQL_DSN")
	viper.BindEnv("mysql.automigrate", "MYSQL_AUTOMIGRATE")
	viper.BindEnv("mysql.max_open_connections", "MYSQL_MAX_OPEN_CONNECTIONS")
	viper.BindEnv("mysql.max_idle_connections", "MYSQL_MAX_IDLE_CONNECTIONS")
	viper.BindEnv("mysql.conn_max_lifetime", "MYSQL_CONN_MAX_LIFETIME")
	viper.BindEnv("mysql.conn_max_idle_time", "MYSQL_CONN_MAX_IDLE_TIME")
	viper.BindEnv("mysql.tls_ca_path", "MYSQL_TLS_CA_PATH")

	// Logger
	viper.BindEnv("logger.level", "LOGGER_LEVEL")
	viper.BindEnv("logger.add_source", "LOGGER_ADD_SOURCE")

	// Sentry (internal/observability). Set in the DO dashboard as SECRET, never in .do/app.yaml.
	viper.BindEnv("sentry.dsn", "SENTRY_DSN")
	viper.BindEnv("sentry.environment", "SENTRY_ENVIRONMENT")

	// HTTP
	viper.BindEnv("http.port", "HTTP_PORT")
	viper.BindEnv("http.address", "HTTP_ADDRESS")
	viper.BindEnv("http.allowed_origins", "HTTP_ALLOWED_ORIGINS")
	viper.BindEnv("http.allow_dev_origins", "HTTP_ALLOW_DEV_ORIGINS")
	_ = viper.BindEnv("http.allowed_origin_regex", "HTTP_ALLOWED_ORIGIN_REGEX")
	viper.BindEnv("http.block_local_origin_writes", "HTTP_BLOCK_LOCAL_ORIGIN_WRITES")

	// Auth
	viper.BindEnv("auth.jwt_secret", "AUTH_JWT_SECRET")
	viper.BindEnv("auth.jwt_issuer", "AUTH_JWT_ISSUER")
	viper.BindEnv("auth.jwt_audience", "AUTH_JWT_AUDIENCE")
	viper.BindEnv("auth.master_password", "AUTH_MASTER_PASSWORD")
	viper.BindEnv("auth.password_hasher_salt_size", "AUTH_PASSWORD_HASHER_SALT_SIZE")
	viper.BindEnv("auth.password_hasher_iterations", "AUTH_PASSWORD_HASHER_ITERATIONS")
	viper.BindEnv("auth.jwt_ttl", "AUTH_JWT_TTL")

	// Storefront account (customer JWT)
	viper.BindEnv("storefront_auth.access_jwt_secret", "STOREFRONT_AUTH_ACCESS_JWT_SECRET")
	viper.BindEnv("storefront_auth.access_jwt_issuer", "STOREFRONT_AUTH_ACCESS_JWT_ISSUER")
	viper.BindEnv("storefront_auth.access_jwt_audience", "STOREFRONT_AUTH_ACCESS_JWT_AUDIENCE")
	viper.BindEnv("storefront_auth.access_jti_revocation_enabled", "STOREFRONT_AUTH_ACCESS_JTI_REVOCATION_ENABLED")
	viper.BindEnv("storefront_auth.access_jwt_ttl", "STOREFRONT_AUTH_ACCESS_JWT_TTL")
	viper.BindEnv("storefront_auth.refresh_ttl", "STOREFRONT_AUTH_REFRESH_TTL")
	viper.BindEnv("storefront_auth.login_challenge_ttl", "STOREFRONT_AUTH_LOGIN_CHALLENGE_TTL")
	viper.BindEnv("storefront_auth.shop_master", "STOREFRONT_AUTH_SHOP_MASTER")
	viper.BindEnv("storefront_auth.login_pepper", "STOREFRONT_AUTH_LOGIN_PEPPER")
	viper.BindEnv("storefront_auth.refresh_pepper", "STOREFRONT_AUTH_REFRESH_PEPPER")
	viper.BindEnv("storefront_auth.magic_link_base_url", "STOREFRONT_AUTH_MAGIC_LINK_BASE_URL")

	// Bucket
	viper.BindEnv("bucket.s3_access_key", "BUCKET_S3_ACCESS_KEY")
	viper.BindEnv("bucket.s3_secret_access_key", "BUCKET_S3_SECRET_ACCESS_KEY")
	viper.BindEnv("bucket.s3_endpoint", "BUCKET_S3_ENDPOINT")
	viper.BindEnv("bucket.s3_bucket_name", "BUCKET_S3_BUCKET_NAME")
	viper.BindEnv("bucket.s3_bucket_location", "BUCKET_S3_BUCKET_LOCATION")
	viper.BindEnv("bucket.base_folder", "BUCKET_BASE_FOLDER")
	viper.BindEnv("bucket.subdomain_endpoint", "BUCKET_SUBDOMAIN_ENDPOINT")
	viper.BindEnv("bucket.readonly_hosts", "BUCKET_S3_READONLY_HOSTS")
	viper.BindEnv("bucket.readonly_buckets", "BUCKET_S3_READONLY_BUCKETS")
	viper.BindEnv("bucket.legacy_bucket_name", "BUCKET_S3_LEGACY_BUCKET_NAME")
	viper.BindEnv("bucket.legacy_base_folder", "BUCKET_S3_LEGACY_BASE_FOLDER")
	viper.BindEnv("bucket.legacy_endpoint", "BUCKET_S3_LEGACY_ENDPOINT")
	viper.BindEnv("bucket.legacy_access_key", "BUCKET_S3_LEGACY_ACCESS_KEY")
	viper.BindEnv("bucket.legacy_secret_access_key", "BUCKET_S3_LEGACY_SECRET_ACCESS_KEY")

	// Mailer
	viper.BindEnv("mailer.sendgrid_api_key", "MAILER_SENDGRID_API_KEY")
	viper.BindEnv("mailer.disabled", "MAILER_DISABLED")
	viper.BindEnv("mailer.from_email", "MAILER_FROM_EMAIL")
	viper.BindEnv("mailer.from_email_name", "MAILER_FROM_EMAIL_NAME")
	viper.BindEnv("mailer.reply_to", "MAILER_REPLY_TO")
	viper.BindEnv("mailer.test_recipients", "MAILER_TEST_RECIPIENTS")
	viper.BindEnv("mailer.worker_interval", "MAILER_WORKER_INTERVAL")
	viper.BindEnv("mailer.max_send_attempts", "MAILER_MAX_SEND_ATTEMPTS")
	viper.BindEnv("mailer.retry_base_interval", "MAILER_RETRY_BASE_INTERVAL")
	viper.BindEnv("mailer.retry_max_interval", "MAILER_RETRY_MAX_INTERVAL")
	viper.BindEnv("mailer.inline_send_lease", "MAILER_INLINE_SEND_LEASE")
	viper.BindEnv("mailer.webhook_secret", "MAILER_WEBHOOK_SECRET")
	viper.BindEnv("mailer.unsubscribe_base_url", "MAILER_UNSUBSCRIBE_BASE_URL")
	viper.BindEnv("mailer.unsubscribe_pepper", "MAILER_UNSUBSCRIBE_PEPPER")

	// Pattern token (private выкройки read path)
	viper.BindEnv("pattern_token.pepper", "PATTERN_TOKEN_PEPPER")
	viper.BindEnv("pattern_token.public_base_url", "PATTERN_TOKEN_PUBLIC_BASE_URL")
	// Standalone Lekalo project revision retention.
	viper.BindEnv("pattern_projects.revision_limit", "PATTERN_PROJECT_REVISION_LIMIT")
	viper.BindEnv("mailer.localization_enabled", "MAILER_LOCALIZATION_ENABLED")
	viper.BindEnv("mailer.resend_requests_per_second", "MAILER_RESEND_REQUESTS_PER_SECOND")
	viper.BindEnv("mailer.resend_burst", "MAILER_RESEND_BURST")
	viper.BindEnv("mailer.transactional_reserve_tokens", "MAILER_TRANSACTIONAL_RESERVE_TOKENS")

	// Email campaign dispatcher
	viper.BindEnv("campaign_dispatch.worker_interval", "CAMPAIGN_DISPATCH_WORKER_INTERVAL")
	viper.BindEnv("campaign_dispatch.fanout_page_size", "CAMPAIGN_DISPATCH_FANOUT_PAGE_SIZE")
	viper.BindEnv("campaign_dispatch.batch_size", "CAMPAIGN_DISPATCH_BATCH_SIZE")
	viper.BindEnv("campaign_dispatch.claim_lease", "CAMPAIGN_DISPATCH_CLAIM_LEASE")
	viper.BindEnv("campaign_dispatch.max_attempts", "CAMPAIGN_DISPATCH_MAX_ATTEMPTS")
	viper.BindEnv("campaign_dispatch.retry_base", "CAMPAIGN_DISPATCH_RETRY_BASE")
	viper.BindEnv("campaign_dispatch.retry_max", "CAMPAIGN_DISPATCH_RETRY_MAX")

	// Order cleanup (stuck Placed orders)
	viper.BindEnv("order_cleanup.worker_interval", "ORDER_CLEANUP_WORKER_INTERVAL")
	viper.BindEnv("order_cleanup.placed_threshold", "ORDER_CLEANUP_PLACED_THRESHOLD")

	// Delivery sync (shipped -> delivered via AfterShip poll + per-carrier timer safety net)
	viper.BindEnv("delivery_sync.enabled", "DELIVERY_SYNC_ENABLED")
	viper.BindEnv("delivery_sync.worker_interval", "DELIVERY_SYNC_WORKER_INTERVAL")
	viper.BindEnv("delivery_sync.fallback_default", "DELIVERY_SYNC_FALLBACK_DEFAULT")

	// AfterShip tracking (real delivery signal)
	viper.BindEnv("aftership.api_key", "AFTERSHIP_API_KEY")
	viper.BindEnv("aftership.webhook_secret", "AFTERSHIP_WEBHOOK_SECRET")

	// Sendcloud (carrier label + tracking-number generation) + warehouse ship-from origin.
	// SENDCLOUD_PUBLIC_KEY/SECRET_KEY are the integration key pair (Basic Auth); blank => the label
	// provider is disabled and operators keep entering tracking numbers manually. SHIP_FROM_COUNTRY
	// is ISO-2. SENDCLOUD_DEFAULT_SHIPPING_OPTION is an optional fallback shipping_option_code.
	viper.BindEnv("shipping_label.public_key", "SENDCLOUD_PUBLIC_KEY")
	viper.BindEnv("shipping_label.secret_key", "SENDCLOUD_SECRET_KEY")
	viper.BindEnv("shipping_label.default_shipping_option", "SENDCLOUD_DEFAULT_SHIPPING_OPTION")
	viper.BindEnv("shipping_label.from_name", "SHIP_FROM_NAME")
	viper.BindEnv("shipping_label.from_company", "SHIP_FROM_COMPANY")
	viper.BindEnv("shipping_label.from_street1", "SHIP_FROM_STREET1")
	viper.BindEnv("shipping_label.from_house_number", "SHIP_FROM_HOUSE_NUMBER")
	viper.BindEnv("shipping_label.from_street2", "SHIP_FROM_STREET2")
	viper.BindEnv("shipping_label.from_city", "SHIP_FROM_CITY")
	viper.BindEnv("shipping_label.from_state", "SHIP_FROM_STATE")
	viper.BindEnv("shipping_label.from_postal_code", "SHIP_FROM_POSTAL_CODE")
	viper.BindEnv("shipping_label.from_country", "SHIP_FROM_COUNTRY")
	viper.BindEnv("shipping_label.from_phone", "SHIP_FROM_PHONE")
	viper.BindEnv("shipping_label.from_email", "SHIP_FROM_EMAIL")

	// Storefront cleanup (expired JTI denylist, login challenges, refresh tokens)
	viper.BindEnv("storefront_cleanup.worker_interval", "STOREFRONT_CLEANUP_WORKER_INTERVAL")

	// Task auto-archive (cards that have remained in DONE past the retention window)
	viper.BindEnv("task_auto_archive.retention_period", "TASK_AUTO_ARCHIVE_RETENTION_PERIOD")
	viper.BindEnv("task_remind.enabled", "TASK_REMIND_ENABLED")
	viper.BindEnv("task_remind.digest_hour", "TASK_REMIND_DIGEST_HOUR")
	viper.BindEnv("task_remind.due_hour", "TASK_REMIND_DUE_HOUR")
	viper.BindEnv("task_remind.timezone", "TASK_REMIND_TIMEZONE")

	// Marketing account aggregate (email segmentation behavioral fields)
	viper.BindEnv("marketing_aggregate.worker_interval", "MARKETING_AGGREGATE_WORKER_INTERVAL")

	// OPEX materialize (book recurring fixed-cost templates into monthly lines)
	viper.BindEnv("opex_materialize.worker_interval", "OPEX_MATERIALIZE_WORKER_INTERVAL")

	// Accounting posting worker (drain the order outbox + pull sources into the double-entry ledger)
	viper.BindEnv("accounting.enabled", "ACCOUNTING_ENABLED")
	viper.BindEnv("accounting.worker_interval", "ACCOUNTING_WORKER_INTERVAL")
	viper.BindEnv("accounting.batch_size", "ACCOUNTING_BATCH_SIZE")
	viper.BindEnv("accounting.start_date", "ACCOUNTING_START_DATE")
	viper.BindEnv("accounting.delivered_recognition_from", "ACCOUNTING_DELIVERED_RECOGNITION_FROM")
	viper.BindEnv("jpk.nip", "JPK_NIP")
	viper.BindEnv("jpk.full_name", "JPK_FULL_NAME")
	viper.BindEnv("jpk.email", "JPK_EMAIL")
	viper.BindEnv("jpk.phone", "JPK_PHONE")
	viper.BindEnv("jpk.tax_office", "JPK_TAX_OFFICE")
	viper.BindEnv("accounting.settled_wait_max", "ACCOUNTING_SETTLED_WAIT_MAX")
	viper.BindEnv("accounting.defect_normal_loss_rate", "ACCOUNTING_DEFECT_NORMAL_LOSS_RATE")

	// Stripe reconcile (orphaned pre-order PaymentIntents)
	viper.BindEnv("stripe_reconcile.enabled", "STRIPE_RECONCILE_ENABLED")
	viper.BindEnv("stripe_reconcile.worker_interval", "STRIPE_RECONCILE_WORKER_INTERVAL")
	viper.BindEnv("stripe_reconcile.pre_order_threshold", "STRIPE_RECONCILE_PRE_ORDER_THRESHOLD")

	// FX sync (external ECB reference rates → costing_fx_rate)
	viper.BindEnv("fx_sync.enabled", "FX_SYNC_ENABLED")
	viper.BindEnv("fx_sync.source_url", "FX_SYNC_SOURCE_URL")
	viper.BindEnv("fx_sync.refresh_interval", "FX_SYNC_REFRESH_INTERVAL")
	viper.BindEnv("fx_sync.http_timeout", "FX_SYNC_HTTP_TIMEOUT")

	// Rates (base currency only; no exchange rates)
	viper.BindEnv("rates.base_currency", "RATES_BASE_CURRENCY")

	// Stripe Payment
	viper.BindEnv("stripe_payment.enabled", "STRIPE_PAYMENT_ENABLED")
	viper.BindEnv("stripe_payment.secret_key", "STRIPE_PAYMENT_SECRET_KEY")
	viper.BindEnv("stripe_payment.pub_key", "STRIPE_PAYMENT_PUB_KEY")
	viper.BindEnv("stripe_payment.invoice_expiration", "STRIPE_PAYMENT_INVOICE_EXPIRATION")
	viper.BindEnv("stripe_payment.webhook_secret", "STRIPE_PAYMENT_WEBHOOK_SECRET")

	// Stripe Payment Test
	viper.BindEnv("stripe_payment_test.enabled", "STRIPE_PAYMENT_TEST_ENABLED")
	viper.BindEnv("stripe_payment_test.secret_key", "STRIPE_PAYMENT_TEST_SECRET_KEY")
	viper.BindEnv("stripe_payment_test.pub_key", "STRIPE_PAYMENT_TEST_PUB_KEY")
	viper.BindEnv("stripe_payment_test.invoice_expiration", "STRIPE_PAYMENT_TEST_INVOICE_EXPIRATION")
	viper.BindEnv("stripe_payment_test.webhook_secret", "STRIPE_PAYMENT_TEST_WEBHOOK_SECRET")

	// Team shops' Stripe (X18-L3, internal/shoppay)
	viper.BindEnv("shop_stripe.connect_client_id", "STRIPE_CONNECT_CLIENT_ID")
	viper.BindEnv("shop_stripe.connect_secret_key", "STRIPE_CONNECT_SECRET_KEY")
	viper.BindEnv("shop_stripe.connect_publishable_key", "STRIPE_CONNECT_PUBLISHABLE_KEY")
	viper.BindEnv("shop_stripe.connect_webhook_secret", "STRIPE_CONNECT_WEBHOOK_SECRET")
	viper.BindEnv("shop_stripe.master", "SHOP_STRIPE_MASTER")

	// Revalidation
	viper.BindEnv("revalidation.project_id", "REVALIDATION_PROJECT_ID")
	viper.BindEnv("revalidation.vercel_api_token", "REVALIDATION_VERCEL_API_TOKEN")
	viper.BindEnv("revalidation.revalidate_secret", "REVALIDATION_REVALIDATE_SECRET")
	viper.BindEnv("revalidation.http_timeout", "REVALIDATION_HTTP_TIMEOUT")
	viper.BindEnv("revalidation.domains", "REVALIDATION_DOMAINS")
	viper.BindEnv("revalidation.shop_master", "SHOP_REVALIDATE_MASTER")

	// Team shops' own domains on the multi-shop Vercel project (X18-L5).
	viper.BindEnv("shop_domains.token", "VERCEL_TOKEN")
	viper.BindEnv("shop_domains.project_id", "VERCEL_PROJECT_ID")
	viper.BindEnv("shop_domains.team_id", "VERCEL_TEAM_ID")

	// GA4 Analytics
	viper.BindEnv("ga4.enabled", "GA4_ENABLED")
	viper.BindEnv("ga4.property_id", "GA4_PROPERTY_ID")
	viper.BindEnv("ga4.credentials_json", "GA4_CREDENTIALS_JSON")

	// GA4 Measurement Protocol (server-side events)
	viper.BindEnv("ga4mp.enabled", "GA4MP_ENABLED")
	viper.BindEnv("ga4mp.measurement_id", "GA4MP_MEASUREMENT_ID")
	viper.BindEnv("ga4mp.api_secret", "GA4MP_API_SECRET")

	// GA4 Sync Worker
	viper.BindEnv("ga4_sync.worker_interval", "GA4_SYNC_WORKER_INTERVAL")
	viper.BindEnv("ga4_sync.bq_interval", "GA4_SYNC_BQ_INTERVAL")
	viper.BindEnv("ga4_sync.lookback_days", "GA4_SYNC_LOOKBACK_DAYS")
	viper.BindEnv("ga4_sync.retention_days", "GA4_SYNC_RETENTION_DAYS")
	viper.BindEnv("ga4_sync.max_backoff_retries", "GA4_SYNC_MAX_BACKOFF_RETRIES")
	viper.BindEnv("ga4_sync.initial_backoff", "GA4_SYNC_INITIAL_BACKOFF")
	viper.BindEnv("ga4_sync.max_backoff", "GA4_SYNC_MAX_BACKOFF")
	viper.BindEnv("ga4_sync.ga4_stale_threshold", "GA4_SYNC_GA4_STALE_THRESHOLD")
	viper.BindEnv("ga4_sync.bq_stale_threshold", "GA4_SYNC_BQ_STALE_THRESHOLD")

	// BigQuery
	viper.BindEnv("bigquery.project_id", "BIGQUERY_PROJECT_ID")
	viper.BindEnv("bigquery.dataset_id", "BIGQUERY_DATASET_ID")
	viper.BindEnv("bigquery.credentials_json", "BIGQUERY_CREDENTIALS_JSON")
	viper.BindEnv("bigquery.query_timeout", "BIGQUERY_QUERY_TIMEOUT")
	viper.BindEnv("bigquery.use_literal_dates", "BIGQUERY_USE_LITERAL_DATES")
	viper.BindEnv("bigquery.circuit_breaker.max_failures", "BIGQUERY_CIRCUIT_BREAKER_MAX_FAILURES")
	viper.BindEnv("bigquery.circuit_breaker.open_timeout", "BIGQUERY_CIRCUIT_BREAKER_OPEN_TIMEOUT")
	viper.BindEnv("bigquery.circuit_breaker.half_open_max_retries", "BIGQUERY_CIRCUIT_BREAKER_HALF_OPEN_MAX_RETRIES")

	// GA4 Circuit Breaker
	viper.BindEnv("ga4.circuit_breaker.max_failures", "GA4_CIRCUIT_BREAKER_MAX_FAILURES")
	viper.BindEnv("ga4.circuit_breaker.open_timeout", "GA4_CIRCUIT_BREAKER_OPEN_TIMEOUT")
	viper.BindEnv("ga4.circuit_breaker.half_open_max_retries", "GA4_CIRCUIT_BREAKER_HALF_OPEN_MAX_RETRIES")

	// OpenRouter (the admin AI text features: note formatting, campaign auto-translation, the design
	// idea draft, EnhanceText, SuggestPrompts, the construction analysis). OPENROUTER_API_KEY is read
	// at boot for the one-time import into the panel (admin → AI providers) and is never a runtime
	// key source since B-33: the key that answers a call is the one stored in the panel, and a
	// deployment whose panel slot is filled may delete the variable. With no stored key (or
	// openrouter switched off in the panel) each feature degrades to a clear "not configured" answer.
	// OPENROUTER_MODEL / BASE_URL / HTTP_TIMEOUT are optional overrides (sane defaults applied).
	viper.BindEnv("openrouter.api_key", "OPENROUTER_API_KEY")
	viper.BindEnv("openrouter.model", "OPENROUTER_MODEL")
	// OPENROUTER_MODEL_ANALYSIS is the optional per-feature slug of the tech-card analysis pass and
	// EnhanceText (empty => the shared slug). It needs this line to exist at all: AutomaticEnv is
	// off above on purpose, so an unbound name reads as empty — which is also exactly what a correct
	// unset override looks like, making a missing binding invisible until somebody wonders why the
	// escalation did nothing.
	viper.BindEnv("openrouter.model_analysis", "OPENROUTER_MODEL_ANALYSIS")
	// OPENROUTER_MODEL_IDEAS is the slug of the PLAYGROUND `Ideas ▾` door (SuggestPrompts): unset =>
	// openrouter.DefaultIdeasModel, `off` => the door is switched off. Explicit for the same reason
	// as the line above: an unbound name reads as empty, and empty is the default.
	viper.BindEnv("openrouter.model_ideas", "OPENROUTER_MODEL_IDEAS")
	viper.BindEnv("openrouter.base_url", "OPENROUTER_BASE_URL")
	viper.BindEnv("openrouter.http_timeout", "OPENROUTER_HTTP_TIMEOUT")

	// OpenRouter IMAGES (design generation, P-2). A SECOND endpoint at the same provider:
	// POST /api/v1/images, whose catalogue (GET /api/v1/images/models) does not overlap the chat
	// one — no `openai/gpt-image-*` slug appears in /api/v1/models at all, so no value of
	// OPENROUTER_MODEL can reach one. See internal/orimages.
	//
	// KEY AND ROOT FALL BACK TO THE CHAT ONES, in that order: it is one OpenRouter account, so a
	// working deployment needs NO new secret to turn pictures on. The dedicated names exist only so
	// the images route can later go to its own proxy without touching code. viper takes the FIRST
	// variable of the list that is set. OPENROUTER_IMAGES_API_KEY is read at boot only and is NOT
	// imported into the panel (one openrouter row serves both clients; a value differing from
	// OPENROUTER_API_KEY is warned about at boot); never a runtime key source since B-33.
	viper.BindEnv("openrouter_images.api_key", "OPENROUTER_IMAGES_API_KEY", "OPENROUTER_API_KEY")
	viper.BindEnv("openrouter_images.base_url", "OPENROUTER_IMAGES_BASE_URL", "OPENROUTER_BASE_URL")
	// The image slug. Empty => orimages.DefaultModel (openai/gpt-image-2 — the raster half of
	// "good raster, then a good vector"; the older gpt-image-1 was kept only for its
	// `background: transparent`, which the band's prompts do not want and the vectoriser does not
	// carry). A slug set here MUST come from the IMAGE catalogue AND accept every parameter the
	// caller sends: the per-model enums differ inside the family, so this override can turn a
	// working deployment into a 400 on every press. See internal/orimages.DefaultModel.
	viper.BindEnv("openrouter_images.model", "OPENROUTER_MODEL_IMAGE")
	// One generation is tens of seconds of provider compute; a timeout shorter than the work bills
	// for a picture nobody receives.
	viper.BindEnv("openrouter_images.http_timeout", "OPENROUTER_IMAGES_TIMEOUT")
	// The read ceiling in BYTES, and on a 0.5 GiB instance it is the OOM guard — tunable so a box
	// that grows needs no deploy and a box that is dying can be rescued by lowering one number.
	viper.BindEnv("openrouter_images.max_response_bytes", "OPENROUTER_IMAGES_MAX_RESPONSE_BYTES")

	// Design generation worker. Six knobs, and only the first one decides anything on its own:
	// with DESIGN_GENERATION_ENABLED unset the worker is not constructed at all, and a run started
	// by hand would sit in `pending` with nobody to claim it — which is why the handler refuses to
	// start one while the flag is off.
	//
	// ⚠ DESIGN_IMAGE_QUALITY defaults to `medium` to AGREE WITH the handler's price reservation.
	// Raising it to `high` without raising the estimate under-reserves roughly fourfold, silently,
	// in the overspending direction. The two numbers are one decision and must move together.
	viper.BindEnv("design_generation.enabled", "DESIGN_GENERATION_ENABLED")
	viper.BindEnv("design_generation.worker_interval", "DESIGN_WORKER_INTERVAL")
	viper.BindEnv("design_generation.batch_size", "DESIGN_WORKER_BATCH_SIZE")
	viper.BindEnv("design_generation.claim_lease", "DESIGN_WORKER_CLAIM_LEASE")
	viper.BindEnv("design_generation.run_timeout", "DESIGN_WORKER_RUN_TIMEOUT")
	viper.BindEnv("design_generation.image_run_cap", "DESIGN_IMAGE_RUN_CAP")
	viper.BindEnv("design_generation.image_quality", "DESIGN_IMAGE_QUALITY")
	// REALISTIC MATERIALS ON 3D (params.threed.pbr). Off by default: a PBR GLB's size is unmeasured
	// and the 64 MiB cap refuses it AFTER the charge. Turn on (true) only after a beta smoke has
	// measured one PBR build per tier under the cap — see designgen.Config.ThreedPBR.
	viper.BindEnv("design_generation.threed_pbr", "DESIGN_THREED_PBR")
	// RUNBLOB_VIDEO_CEILING_USD (B-32) — the most one video clip reserves against the day, a MONEY
	// knob like FAL_UNITS_CEILING_3D: the door holds it per clip and the submit logs a runblob price
	// above it. Unset or unparseable = designgen.DefaultVideoCeilingUSD (1.50). Unbound, a number
	// the owner set in the dashboard would never reach the door.
	viper.BindEnv("design_generation.video_ceiling_usd", "RUNBLOB_VIDEO_CEILING_USD")
	// THE PHASE-3 ENGINE ROWS (B-16): Gemini 3 Pro Image and Seedream 5 Pro in the per-run engine
	// table. Off by default — each is the owner's money decision after the beta cost ledger; see
	// designgen.Config.EngineGemini. Unbound, the owner turns one on and the picker never shows it.
	viper.BindEnv("design_generation.engine_gemini", "DESIGN_ENGINE_GEMINI")
	viper.BindEnv("design_generation.engine_seedream", "DESIGN_ENGINE_SEEDREAM")

	// fal.ai (3D generation, K-10). A provider with a key of its own — nothing here falls back to an
	// OpenRouter variable, because that account cannot pay for a fal request.
	//
	// EVERY LINE BELOW IS LOAD-BEARING IN A SILENT WAY: viper.AutomaticEnv
	// is off in this package on purpose, so a variable without its own BindEnv reads as EMPTY — and
	// empty is also what a correctly-unset optional override looks like. A forgotten line here does
	// not fail, log or differ visibly; it just means the number somebody set in the DO dashboard is
	// never the number the process uses.
	//
	// ⚠️ These are set IN THE DIGITALOCEAN DASHBOARD, never in .do/app.yaml: pushing the spec deploys
	// prod and overwrites live SECRET values with the empty ones in the file.

	// FAL_KEY is read at boot for the one-time import into the panel (admin → AI providers) and is
	// never a runtime key source since B-33: with no stored key the client is disabled and
	// StartDesignRun refuses a threed run IN WORDS, before anything is reserved or charged.
	viper.BindEnv("fal.api_key", "FAL_KEY")
	// The queue root. Empty => https://queue.fal.run. For tests and a proxy, not a knob.
	viper.BindEnv("fal.base_url", "FAL_BASE_URL")
	// The 3D slug. Empty => fal.DefaultModel3D (`meshy/v7/multi-image-to-3d`; it was hitem3d until
	// the owner asked for meshy). ⚠ THE DEFAULT IS MOVED IN CODE, NOT THROUGH THIS VARIABLE:
	// updating the DigitalOcean spec is itself a deployment of whatever master holds, so a model
	// change made here would carry an unrelated release with it. This override is for an operator
	// who has to move off a slug NOW — the reason orimages.DefaultModel is overridable too: a slug
	// the provider retires turns every press into a 404, and an operator must be able to move off it
	// without a deploy. A 404 on the submit path is reported as a RETIRED MODEL, never as a busy service.
	//
	// MOVING IT DOES NOT ORPHAN THE BUILDS IN FLIGHT UNDER THE OLD SLUG: a request id the configured
	// namespace does not know is looked for in the others before it is given up — see
	// fal.locateRequest and fal.retiredModel3D, which is also where the one uncovered move is named
	// (one override replaced straight by another).
	viper.BindEnv("fal.model_3d", "FAL_MODEL_3D")
	// The BACKGROUND-REMOVAL slug. Empty => fal.DefaultModelCutout (`fal-ai/birefnet/v2`).
	//
	// ⚠ THE DEFAULT IS A LICENCE DECISION, NOT A QUALITY ONE, so this override is an emergency
	// wheel rather than a knob: BiRefNet is MIT, while the neighbouring matting weights of the same
	// architecture (BRIA RMBG-2.0, which is what `rembg` loads unless told otherwise) are CC BY-NC —
	// commercial use only under a separate agreement. Pointing this variable at a model somebody
	// picked for its edges is how a licence obligation arrives without anyone deciding to take it on.
	viper.BindEnv("fal.model_cutout", "FAL_MODEL_CUTOUT")
	viper.BindEnv("fal.http_timeout", "FAL_HTTP_TIMEOUT")
	viper.BindEnv("fal.poll_interval", "FAL_POLL_INTERVAL")
	viper.BindEnv("fal.poll_timeout", "FAL_POLL_TIMEOUT")
	viper.BindEnv("fal.download_timeout", "FAL_DOWNLOAD_TIMEOUT")
	// Price of one fal billable unit in USD — the only bridge from x-fal-billable-units to money.
	// Unset falls back to a documented estimate, deliberately: recording a plausible cost is better
	// than recording zero, which would make every paid 3D build read as free in the ledger.
	viper.BindEnv("fal.unit_usd", "FAL_UNIT_USD")
	// Price of one billable unit of the BACKGROUND-REMOVAL route. It is a SECOND variable and not a
	// reuse of FAL_UNIT_USD because the two routes' units differ by two orders of magnitude: one
	// number for both would price a two-cent cut-out at a dollar, or a dollar-plus turntable at two
	// cents, depending only on which route the operator had in mind when they typed it.
	viper.BindEnv("fal.unit_usd_cutout", "FAL_UNIT_USD_CUTOUT")
	// The most billable units ONE 3D build may report. Read only when FAL_UNIT_USD is set: a build
	// then books `FAL_UNIT_USD × units`, and the door reserves `FAL_UNIT_USD × this` so the
	// reservation is never below the booking. A tariff WITHOUT this ceiling closes the 3D door in
	// words (there is no number to reserve); unset both to book fal's published per-build price.
	viper.BindEnv("fal.units_ceiling_3d", "FAL_UNITS_CEILING_3D")
	// PLAYGROUND phase 3 — the generic JSON routes (fal/generic.go): tile 9 «Extend Image»
	// (outpaint; empty => fal.DefaultModelOutpaint `fal-ai/flux-2-pro/outpaint`, the fallback is
	// `fal-ai/bria/expand`) and tile 10's mask retouch (fill; empty => `fal-ai/flux-pro/v1/fill`).
	// Each has its OWN tariff (units differ per model) and its OWN units ceiling: a tariff set
	// without its ceiling closes that kind at the door (route_reserve_unbounded) — unset both to
	// book the code ceiling per request ($0.12 outpaint, $0.15 fill).
	viper.BindEnv("fal.model_outpaint", "FAL_MODEL_OUTPAINT")
	viper.BindEnv("fal.model_fill", "FAL_MODEL_FILL")
	viper.BindEnv("fal.unit_usd_outpaint", "FAL_UNIT_USD_OUTPAINT")
	viper.BindEnv("fal.units_ceiling_outpaint", "FAL_UNITS_CEILING_OUTPAINT")
	viper.BindEnv("fal.unit_usd_fill", "FAL_UNIT_USD_FILL")
	viper.BindEnv("fal.units_ceiling_fill", "FAL_UNITS_CEILING_FILL")
	// H3 — fal as an image.generate transport (fal/images.go): the slug a route row `image.generate →
	// fal` draws when it names no model. Empty => fal.DefaultModelImage (`fal-ai/flux-pro/v1.1`). A row's
	// own model always wins; this is the emergency wheel for a retired default, like FAL_MODEL_CUTOUT.
	viper.BindEnv("fal.model_image", "FAL_MODEL_IMAGE")

	// AI providers (internal/aiprov). AI_KEYS_MASTER_KEY is the master key that seals the provider
	// keys an admin stores in the panel (base64 of 32 random bytes, one per environment). REQUIRED
	// since B-33: the panel is the only key source, so unset means the panel cannot store keys, the
	// boot import has nowhere to put the env values, and NO provider can be called (one ERROR line at
	// boot says so). keyring.New refuses a value that is not base64 of exactly 32 bytes. Load-bearing
	// in the same silent way as every line above: unbound, the variable set in the DO console reads
	// as empty and the panel says "not set" on a deployment where it WAS set.
	//
	// ⚠️ Set IN THE DIGITALOCEAN CONSOLE, never pushed from .do/app.yaml: the spec carries it EMPTY,
	// and applying the spec overwrites the live value — every stored key becomes unreadable at once.
	viper.BindEnv("ai.keys_master_key", "AI_KEYS_MASTER_KEY")

	// Provider cost reconciliation is safe-on by default: every request is a free report read, and
	// an absent provider key means no request. These variables exist for an operational kill switch
	// and cadence changes without a deploy; the defaults come from reconcile.DefaultConfig above.
	viper.BindEnv("ai_reconcile.enabled", "AI_RECONCILE_ENABLED")
	viper.BindEnv("ai_reconcile.interval", "AI_RECONCILE_INTERVAL")
}
