package store

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"embed"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"log/slog"

	"github.com/go-sql-driver/mysql"
	"github.com/jekabolt/grbpwr-manager/internal/cache"
	"github.com/jekabolt/grbpwr-manager/internal/dependency"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/health"
	"github.com/jekabolt/grbpwr-manager/internal/store/account"
	"github.com/jekabolt/grbpwr-manager/internal/store/accounting"
	"github.com/jekabolt/grbpwr-manager/internal/store/admin"
	"github.com/jekabolt/grbpwr-manager/internal/store/ai"
	"github.com/jekabolt/grbpwr-manager/internal/store/bqcache"
	"github.com/jekabolt/grbpwr-manager/internal/store/campaign"
	"github.com/jekabolt/grbpwr-manager/internal/store/communication"
	"github.com/jekabolt/grbpwr-manager/internal/store/content"
	"github.com/jekabolt/grbpwr-manager/internal/store/design"
	"github.com/jekabolt/grbpwr-manager/internal/store/dictionary"
	"github.com/jekabolt/grbpwr-manager/internal/store/fileslibrary"
	"github.com/jekabolt/grbpwr-manager/internal/store/fitting"
	"github.com/jekabolt/grbpwr-manager/internal/store/fulfillment"
	"github.com/jekabolt/grbpwr-manager/internal/store/ga4data"
	"github.com/jekabolt/grbpwr-manager/internal/store/inventory"
	"github.com/jekabolt/grbpwr-manager/internal/store/language"
	"github.com/jekabolt/grbpwr-manager/internal/store/library"
	"github.com/jekabolt/grbpwr-manager/internal/store/membership"
	"github.com/jekabolt/grbpwr-manager/internal/store/metrics"
	"github.com/jekabolt/grbpwr-manager/internal/store/model"
	"github.com/jekabolt/grbpwr-manager/internal/store/order"
	"github.com/jekabolt/grbpwr-manager/internal/store/patternobject"
	"github.com/jekabolt/grbpwr-manager/internal/store/patternproject"
	"github.com/jekabolt/grbpwr-manager/internal/store/product"
	"github.com/jekabolt/grbpwr-manager/internal/store/productionrun"
	"github.com/jekabolt/grbpwr-manager/internal/store/promo"
	"github.com/jekabolt/grbpwr-manager/internal/store/sample"
	"github.com/jekabolt/grbpwr-manager/internal/store/settings"
	"github.com/jekabolt/grbpwr-manager/internal/store/storeutil"
	"github.com/jekabolt/grbpwr-manager/internal/store/support"
	"github.com/jekabolt/grbpwr-manager/internal/store/task"
	"github.com/jekabolt/grbpwr-manager/internal/store/techcard"
	"github.com/jekabolt/grbpwr-manager/internal/store/techcardfiles"
	"github.com/jekabolt/grbpwr-manager/internal/store/tenantdb"
	"github.com/jekabolt/grbpwr-manager/internal/store/workshop"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
	"github.com/jmoiron/sqlx"
	migrate "github.com/rubenv/sql-migrate"

	_ "github.com/golang-migrate/migrate/v4/database/mysql"
)

// Default connection-pool lifetimes used when the corresponding config field
// is unset (zero). A 5m lifetime avoids frequent TLS re-handshakes to managed
// MySQL under steady load while still cycling connections regularly.
const (
	defaultConnMaxLifetime = 5 * time.Minute
	defaultConnMaxIdleTime = 1 * time.Minute
)

// Config defines configurations to connect database
type Config struct {
	DSN                string        `mapstructure:"dsn"`
	Automigrate        bool          `mapstructure:"automigrate"`
	MaxOpenConnections int           `mapstructure:"max_open_connections"`
	MaxIdleConnections int           `mapstructure:"max_idle_connections"`
	ConnMaxLifetime    time.Duration `mapstructure:"conn_max_lifetime"`
	ConnMaxIdleTime    time.Duration `mapstructure:"conn_max_idle_time"`
	TLSCAPath          string        `mapstructure:"tls_ca_path"`
	// Tenant routes the shared pool per ctx team (02-DESIGN §1). Zero value = teams mode off with
	// team #1 on the DSN database: every call runs where it ran before, and a call without a team
	// in ctx is counted (tenant_missing_ctx_total). Set by app from the platform config.
	Tenant tenantdb.Options `mapstructure:"-"`
}

// tenantOptions fills team #1 from the DSN database when the caller left Tenant unset.
func (c Config) tenantOptions() (tenantdb.Options, error) {
	o := c.Tenant
	if o.Team1.ID == 0 {
		mc, err := mysql.ParseDSN(c.DSN)
		if err != nil {
			return o, fmt.Errorf("parse dsn: %w", err)
		}
		o.Team1 = tenant.TeamOne(mc.DBName)
	}
	return o, nil
}

// openPool opens the tenant-routing pool with the configured limits.
func openPool(cfg Config) (*sqlx.DB, *tenantdb.Connector, error) {
	o, err := cfg.tenantOptions()
	if err != nil {
		return nil, nil, err
	}
	d, router, err := tenantdb.Open(cfg.DSN, o)
	if err != nil {
		return nil, nil, err
	}
	if cfg.MaxOpenConnections > 0 {
		d.SetMaxOpenConns(cfg.MaxOpenConnections)
	}
	if cfg.MaxIdleConnections > 0 {
		d.SetMaxIdleConns(cfg.MaxIdleConnections)
	}
	d.SetConnMaxLifetime(cfg.connMaxLifetime())
	d.SetConnMaxIdleTime(cfg.connMaxIdleTime())
	return d, router, nil
}

// connMaxLifetime returns the configured connection max lifetime or the default
// when unset.
func (c Config) connMaxLifetime() time.Duration {
	if c.ConnMaxLifetime > 0 {
		return c.ConnMaxLifetime
	}
	return defaultConnMaxLifetime
}

// connMaxIdleTime returns the configured connection max idle time or the default
// when unset.
func (c Config) connMaxIdleTime() time.Duration {
	if c.ConnMaxIdleTime > 0 {
		return c.ConnMaxIdleTime
	}
	return defaultConnMaxIdleTime
}

// MYSQLStore implements methods to access MYSQL database
type MYSQLStore struct {
	db dependency.DB
	// router is the tenant-routing connector under db (counters for G1).
	router *tenantdb.Connector
	txDB   txDB
	ts     time.Time
	close  context.CancelFunc

	// Sub-stores (composed for transaction propagation)
	productStore        *product.Store
	orderStore          *order.Store
	bqcache             *bqcache.Store
	ga4                 *ga4data.Store
	syncStatus          *ga4data.SyncStatusStore
	metrics             *metrics.Store
	content             *content.Store
	campaignStore       *campaign.Store
	settingsStore       *settings.Store
	dictionaryStore     *dictionary.Store
	comm                *communication.Store
	supportStore        *support.Store
	adminStore          *admin.Store
	promoStore          *promo.Store
	langStore           *language.Store
	accountStore        *account.Store
	membershipStore     *membership.Store
	modelStore          *model.Store
	fittingStore        *fitting.Store
	taskStore           *task.Store
	filesStore          *fileslibrary.Store
	libraryStore        *library.Store
	techCardFiles       *techcardfiles.Store
	fulfillmentStore    *fulfillment.Store
	techCardStore       *techcard.Store
	productionRunStore  *productionrun.Store
	materialStockStore  *inventory.Store
	sampleStore         *sample.Store
	accounting          *accounting.Store
	patternObjectStore  *patternobject.Store
	patternProjectStore *patternproject.Store
	workshopStore       *workshop.Store
	aiStore             *ai.Store
	designStore         *design.Store
}

// resolveCertPath resolves @certs paths to the config/certs directory
func resolveCertPath(path string) string {
	if strings.HasPrefix(path, "@certs/") {
		configPaths := []string{
			"./config/certs",
			"config/certs",
			"$HOME/config/grbpwr-products-manager/certs",
			"/etc/grbpwr-products-manager/certs",
		}

		certFile := strings.TrimPrefix(path, "@certs/")
		for _, basePath := range configPaths {
			if strings.HasPrefix(basePath, "$") {
				basePath = os.ExpandEnv(basePath)
			}
			fullPath := filepath.Join(basePath, certFile)
			if _, err := os.Stat(fullPath); err == nil {
				return fullPath
			}
		}
		return filepath.Join("./config/certs", certFile)
	}
	return path
}

// bakedCACertPath is the DO managed-MySQL CA certificate shipped in the runtime
// image (see Dockerfile). It is the fallback CA source when the DSN requires
// tls=custom but no CA path/env is configured.
const bakedCACertPath = "/etc/grbpwr-products-manager/certs/ca-certificate.crt"

// registerTLSConfig registers a custom TLS configuration with the MySQL driver
func registerTLSConfig(cfg Config) error {
	var caCert []byte
	var err error

	// If the DSN asks for tls=custom (the canonical form the DSN builder, beta, and
	// CLAUDE.md all use) but no CA source is configured, fall back to the CA baked
	// into the image. Without this a DSN rotated to tls=custom would leave "custom"
	// unregistered and crash the driver with "unknown config name: custom" on boot —
	// and since prod auto-migrates on deploy, that is a hard crash-loop. Beta sets
	// MYSQL_TLS_CA_PATH explicitly; this makes prod safe even when that env is unset.
	// MYSQL_TLS_CA_CERT carries the PEM itself; App Platform env keys cannot contain the dot of
	// db.CA_CERT, so a numbered beta binds its own cluster's CA (${env-db.CA_CERT}) through it.
	if cfg.TLSCAPath == "" && dbCACertPEM() == "" && strings.Contains(cfg.DSN, "tls=custom") {
		cfg.TLSCAPath = bakedCACertPath
	}

	if dbCACert := dbCACertPEM(); dbCACert != "" {
		caCert = []byte(dbCACert)
		slog.Default().Info("using CA certificate from environment variable")
	} else if cfg.TLSCAPath != "" {
		certPath := resolveCertPath(cfg.TLSCAPath)
		caCert, err = os.ReadFile(certPath)
		if err != nil {
			return fmt.Errorf("failed to read CA certificate from %s: %w", certPath, err)
		}
		slog.Default().Info("using CA certificate from file", "path", certPath)
	} else {
		return nil
	}

	caCertPool := x509.NewCertPool()
	if !caCertPool.AppendCertsFromPEM(caCert) {
		return fmt.Errorf("failed to parse CA certificate")
	}

	tlsConfig := &tls.Config{
		RootCAs: caCertPool,
	}

	mysql.RegisterTLSConfig("custom", tlsConfig)
	return nil
}

// New connects to the database, applies migrations and returns a new MYSQLStore object.
func New(ctx context.Context, cfg Config) (*MYSQLStore, error) {
	if err := registerTLSConfig(cfg); err != nil {
		return nil, fmt.Errorf("failed to register TLS config: %w", err)
	}

	d, router, err := openPool(cfg)
	if err != nil {
		return nil, fmt.Errorf("couldn't open database : %w", err)
	}

	pingCtx, pingCancel := context.WithTimeout(ctx, 10*time.Second)
	defer pingCancel()
	if err := d.PingContext(pingCtx); err != nil {
		d.Close()
		return nil, fmt.Errorf("failed to ping database: %w", err)
	}

	if cfg.Automigrate {
		slog.Default().InfoContext(ctx, "applying migrations")
		migrateCtx, migrateCancel := context.WithTimeout(ctx, 5*time.Minute)
		defer migrateCancel()
		if err := MigrateDSN(migrateCtx, cfg.DSN); err != nil {
			d.Close()
			return nil, fmt.Errorf("migration failed: %w", err)
		}
	}

	ctx, c := context.WithCancel(ctx)
	ss := &MYSQLStore{
		// Unsafe: ignore DB columns that have no matching struct field. Beta applies
		// every migration via automigrate ahead of prod, so a column added by a
		// migration whose struct field was not (yet) added would otherwise make every
		// SELECT * on that table fail (struct scan: missing destination name ...).
		// This keeps reads resilient to that schema/struct drift; transactions inherit
		// the flag from the DB in sqlx.
		db:     d.Unsafe(),
		close:  c,
		router: router,
	}
	initSubStores(ss)

	di, err := ss.settingsStore.GetDictionaryInfo(ctx)
	if err != nil {
		return nil, fmt.Errorf("can't get dictionary info: %w", err)
	}

	hf, err := ss.Hero().GetHero(ctx)
	if err != nil {
		return nil, fmt.Errorf("can't get hero: %w", err)
	}

	err = cache.InitConsts(ctx, di, hf)
	if err != nil {
		return nil, fmt.Errorf("can't init consts: %w", err)
	}
	ss.EnableTeamCache()

	// КАТАЛОГ РАБОТ (0329) В ПАМЯТЬ ПРОЦЕССА — ровно там же и по той же причине, что словари выше.
	// Он правится ТОЛЬКО миграцией, то есть только вместе с перезапуском: кэша с инвалидацией здесь
	// стеречь нечего, а разбор payload'а (internal/dto) — чистая функция без базы, и правилам оси
	// «работа» (0330) каталог иначе не достать вовсе.
	//
	// ОШИБКА ЧТЕНИЯ НЕ РОНЯЕТ СТАРТ, И ЭТО ВЗВЕШЕННЫЙ ВЫБОР. Уронить — значит поставить весь
	// сервис в зависимость от одного SELECT'а ради правила, которое касается одной колонки;
	// на DigitalOcean провалившийся старт откатывает деплой целиком. Пропустить молча — хуже:
	// правило перестало бы существовать, а незнакомый токен упирался бы во внешний ключ голым 1452.
	// Поэтому: громкая запись в лог, снимок остаётся пустым, и сохранение шага С РАБОТОЙ отказывает
	// поимённо. Шаг без работы — сегодня каждый шаг обеих баз — не затронут.
	// ПУСТОЙ КАТАЛОГ ГРОМЧЕ ОШИБКИ ЧТЕНИЯ, А НЕ ТИШЕ: ноль строк в operation_work означает, что 0329
	// на этой базе не прошла, и это то же «процесс каталога не знает», только без единой ошибки от
	// драйвера. entity.SetOperationWorkCatalog пустой срез не публикует намеренно (см. её шапку) —
	// здесь остаётся сказать об этом вслух.
	if works, wErr := ss.techCardStore.GetOperationWorkCatalog(ctx); wErr != nil {
		slog.Default().ErrorContext(ctx, "can't load the operation work catalog; saving a step WITH a work will be refused until the next restart",
			slog.String("err", wErr.Error()))
	} else if len(works) == 0 {
		slog.Default().ErrorContext(ctx, "the operation work catalog is EMPTY (migration 0329 did not seed this database); saving a step WITH a work will be refused until the next restart")
	} else {
		entity.SetOperationWorkCatalog(works)
		slog.Default().InfoContext(ctx, "operation work catalog loaded", slog.Int("works", len(works)))
	}

	// LEGACY SEAM STAMPS (prod 10.11): rows stamped in the interlining-inclusive form read fresh only
	// while the fusing sheet they were stamped over is current or still in its history. Re-stamp the
	// ones that read fresh in today's form so a later regeneration or a history trim cannot stale
	// them. Rows that read stale are left alone. Idempotent; never fatal — a failed pass only leaves
	// rows as they were.
	if ns, nf, rErr := ss.techCardStore.RestampLegacySeamFingerprints(ctx); rErr != nil {
		slog.Default().ErrorContext(ctx, "can't re-stamp legacy seam fingerprints", slog.String("err", rErr.Error()))
	} else if ns+nf > 0 {
		slog.Default().WarnContext(ctx, "re-stamped legacy seam fingerprints", slog.Int("seams", ns), slog.Int("folds", nf))
	}

	// SKU redesign task 13: repair eligible identities, then enforce the catalog-wide SKU
	// postcondition before the store becomes ready. Frozen/deleted rows are included in verification.
	if err := ss.productStore.BackfillSKUs(ctx); err != nil {
		c()
		if closeErr := d.Close(); closeErr != nil {
			slog.ErrorContext(ctx, "close database after SKU readiness failure", slog.String("err", closeErr.Error()))
		}
		return nil, fmt.Errorf("sku readiness check failed: %w", err)
	}

	// CUSTOM BOARDS (0420): a pre-0420 binary's MoveTask rewrites only task.board and leaves
	// board_id stale. Heal team #1 once during legacy boot. The post-deploy-overlap pass lives in
	// app/teams_workers.go so it can visit every active team without extending boot for them.
	if n, hErr := ss.taskStore.HealTaskBoardIds(ctx); hErr != nil {
		slog.Default().ErrorContext(ctx, "can't heal task board ids", slog.String("pass", "startup"), slog.String("err", hErr.Error()))
	} else if n > 0 {
		slog.Default().WarnContext(ctx, "healed task board ids", slog.String("pass", "startup"), slog.Int64("rows", n))
	}

	go func() {
		<-ctx.Done()
		d.Close()
	}()

	return ss, nil
}

//go:embed sql
var fs embed.FS

// Migrate applies the embedded migrations on the caller's pool, with no lock-wait bound and no
// cancellation. Tests only: a server start goes through MigrateDSN.
func Migrate(db *sql.DB) error {
	m := &migrate.EmbedFileSystemMigrationSource{
		FileSystem: fs,
		Root:       "sql",
	}
	if _, err := migrate.Exec(db, "mysql", m, migrate.Up); err != nil {
		return fmt.Errorf("db migrations have failed: %w", err)
	}
	return nil
}

// NewForTest creates a new store instance for testing without initializing cache
func NewForTest(ctx context.Context, cfg Config) (*MYSQLStore, error) {
	if err := registerTLSConfig(cfg); err != nil {
		return nil, fmt.Errorf("failed to register TLS config: %w", err)
	}

	d, router, err := openPool(cfg)
	if err != nil {
		return nil, fmt.Errorf("couldn't open database : %w", err)
	}

	pingCtx, pingCancel := context.WithTimeout(ctx, 10*time.Second)
	defer pingCancel()
	if err := d.PingContext(pingCtx); err != nil {
		d.Close()
		return nil, fmt.Errorf("failed to ping database: %w", err)
	}

	if cfg.Automigrate {
		slog.Default().InfoContext(ctx, "applying migrations")
		migrateCtx, migrateCancel := context.WithTimeout(ctx, 5*time.Minute)
		defer migrateCancel()
		if err := MigrateDSN(migrateCtx, cfg.DSN); err != nil {
			d.Close()
			return nil, fmt.Errorf("migration failed: %w", err)
		}
	}

	ctx, c := context.WithCancel(ctx)
	ss := &MYSQLStore{
		// Unsafe: ignore DB columns that have no matching struct field. Beta applies
		// every migration via automigrate ahead of prod, so a column added by a
		// migration whose struct field was not (yet) added would otherwise make every
		// SELECT * on that table fail (struct scan: missing destination name ...).
		// This keeps reads resilient to that schema/struct drift; transactions inherit
		// the flag from the DB in sqlx.
		db:     d.Unsafe(),
		close:  c,
		router: router,
	}
	initSubStores(ss)

	go func() {
		<-ctx.Done()
		d.Close()
	}()

	return ss, nil
}

// initSubStores initializes composed sub-stores for the given MYSQLStore.
func initSubStores(ms *MYSQLStore) {
	base := storeutil.Base{DB: ms.db, Now: ms.Now}
	ms.langStore = language.New(base)
	ms.promoStore = promo.New(base)
	ms.comm = communication.New(base, ms.Tx)
	ms.supportStore = support.New(base)
	ms.adminStore = admin.New(base, ms.Tx)
	ms.settingsStore = settings.New(base, ms.Tx, func() dependency.Repository { return ms })
	ms.dictionaryStore = dictionary.New(base, ms.Tx)
	ms.productStore = product.New(base, ms.Tx, func() dependency.Repository { return ms })
	ms.bqcache = bqcache.New(base)
	ms.ga4 = ga4data.New(base, ms.Tx)
	ms.syncStatus = ga4data.NewSyncStatus(base, ms.Tx)
	ms.metrics = metrics.New(base, ms)
	ms.accounting = accounting.New(base, ms)
	ms.content = content.New(base, ms.Tx, func() dependency.Repository { return ms })
	ms.campaignStore = campaign.New(base, ms.Tx)
	ms.orderStore = order.New(base, ms.Tx, func() dependency.Repository { return ms })
	ms.accountStore = account.New(base, ms.Tx)
	ms.membershipStore = membership.New(base, ms.Tx)
	ms.modelStore = model.New(base, ms.Tx)
	ms.fittingStore = fitting.New(base, ms.Tx)
	ms.taskStore = task.New(base, ms.Tx)
	ms.filesStore = fileslibrary.New(base, ms.Tx)
	ms.libraryStore = library.New(base, ms.Tx)
	ms.techCardFiles = techcardfiles.New(base, ms.Tx)
	ms.fulfillmentStore = fulfillment.New(base, ms.Tx)
	ms.techCardStore = techcard.New(base, ms.Tx, ms.readTx, func() dependency.Repository { return ms })
	ms.productionRunStore = productionrun.New(base, ms.Tx)
	ms.materialStockStore = inventory.New(base, ms.Tx)
	ms.sampleStore = sample.New(base, ms.Tx)
	ms.patternObjectStore = patternobject.New(base)
	ms.patternProjectStore = patternproject.New(base, ms.Tx)
	ms.workshopStore = workshop.New(base, ms.Tx)
	// readTx: GetConfig reads the whole AI config, and SpendReport its four reads, in one REPEATABLE
	// READ snapshot each (see store/ai).
	ms.aiStore = ai.New(base, ms.Tx, ms.readTx)
	// readTx is a SECOND argument here and not a duplicate of Tx: GetBand runs its page and its
	// aggregates inside one REPEATABLE READ snapshot, and a counter taken outside that snapshot
	// would caption a page it disagrees with.
	ms.designStore = design.New(base, ms.Tx, ms.readTx)
}

// initSubStoresForTx initializes sub-stores for a transactional MYSQLStore.
func initSubStoresForTx(txStore *MYSQLStore, outerTx func(context.Context, func(context.Context, dependency.Repository) error) error) {
	base := storeutil.Base{DB: txStore.db, Now: txStore.Now}
	txStore.langStore = language.New(base)
	txStore.promoStore = promo.New(base)
	txStore.comm = communication.New(base, outerTx)
	txStore.supportStore = support.New(base)
	txStore.adminStore = admin.New(base, outerTx)
	txStore.settingsStore = settings.New(base, outerTx, func() dependency.Repository { return txStore })
	txStore.dictionaryStore = dictionary.New(base, outerTx)
	txStore.productStore = product.New(base, outerTx, func() dependency.Repository { return txStore })
	txStore.bqcache = bqcache.New(base)
	txStore.ga4 = ga4data.New(base, outerTx)
	txStore.syncStatus = ga4data.NewSyncStatus(base, outerTx)
	txStore.metrics = metrics.New(base, txStore)
	txStore.accounting = accounting.New(base, txStore)
	txStore.content = content.New(base, outerTx, func() dependency.Repository { return txStore })
	txStore.campaignStore = campaign.New(base, outerTx)
	txStore.orderStore = order.New(base, outerTx, func() dependency.Repository { return txStore })
	txStore.accountStore = account.New(base, outerTx)
	txStore.membershipStore = membership.New(base, outerTx)
	txStore.modelStore = model.New(base, outerTx)
	txStore.fittingStore = fitting.New(base, outerTx)
	txStore.taskStore = task.New(base, outerTx)
	txStore.filesStore = fileslibrary.New(base, outerTx)
	txStore.libraryStore = library.New(base, outerTx)
	txStore.techCardFiles = techcardfiles.New(base, outerTx)
	txStore.fulfillmentStore = fulfillment.New(base, outerTx)
	txStore.techCardStore = techcard.New(base, outerTx, outerTx, func() dependency.Repository { return txStore })
	txStore.productionRunStore = productionrun.New(base, outerTx)
	txStore.materialStockStore = inventory.New(base, outerTx)
	txStore.sampleStore = sample.New(base, outerTx)
	txStore.patternObjectStore = patternobject.New(base)
	txStore.patternProjectStore = patternproject.New(base, outerTx)
	txStore.workshopStore = workshop.New(base, outerTx)
	// NOT outerTx for the read role: outerTx is the ROOT store's Tx (txBegin), a second transaction on
	// another connection. GetConfig reads through txStore itself — the enclosing transaction.
	txStore.aiStore = ai.NewInTx(base, outerTx, txStore)
	// Inside a transaction both roles collapse onto outerTx, exactly as techcard does: a nested
	// begin is not available, and the enclosing transaction is already the snapshot.
	txStore.designStore = design.New(base, outerTx, outerTx)
}

func (ms *MYSQLStore) Close() {
	// Nil-safe: a failed store.New hands back a typed nil that App.Stop still closes.
	if ms == nil || ms.close == nil {
		return
	}
	ms.close()
}

// Stats returns connection-pool statistics for the underlying *sql.DB, mapped
// into health.DBStats so the http/health packages don't import database/sql or
// the store. ms.db is a *sqlx.DB (see store.New: d.Unsafe()), which embeds the
// *sql.DB whose Stats() this reports. Returns a zero value if the handle does
// not expose Stats (e.g. inside a transaction), so the status endpoint degrades
// gracefully instead of panicking.
func (ms *MYSQLStore) Stats() health.DBStats {
	type statser interface{ Stats() sql.DBStats }
	s, ok := ms.db.(statser)
	if !ok {
		return health.DBStats{}
	}
	st := s.Stats()
	return health.DBStats{
		OpenConnections:    st.OpenConnections,
		InUse:              st.InUse,
		Idle:               st.Idle,
		WaitCount:          st.WaitCount,
		WaitDuration:       st.WaitDuration,
		MaxOpenConnections: st.MaxOpenConnections,
	}
}

// Ping checks database connectivity by executing a simple query
func (ms *MYSQLStore) Ping(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	var result int
	err := ms.db.QueryRowxContext(ctx, "SELECT 1").Scan(&result)
	if err != nil {
		return fmt.Errorf("database ping failed: %w", err)
	}
	return nil
}

// ========== Repository Accessor Methods ==========

func (ms *MYSQLStore) Products() dependency.Products               { return ms.productStore }
func (ms *MYSQLStore) Order() dependency.Order                     { return ms.orderStore }
func (ms *MYSQLStore) BQCache() dependency.BQCacheStore            { return ms.bqcache }
func (ms *MYSQLStore) GA4Data() dependency.GA4DataStore            { return ms.ga4 }
func (ms *MYSQLStore) SyncStatus() dependency.SyncStatusStore      { return ms.syncStatus }
func (ms *MYSQLStore) Metrics() dependency.Metrics                 { return ms.metrics }
func (ms *MYSQLStore) Retention() dependency.Retention             { return ms.metrics }
func (ms *MYSQLStore) Inventory() dependency.Inventory             { return ms.metrics }
func (ms *MYSQLStore) Analytics() dependency.Analytics             { return ms.metrics }
func (ms *MYSQLStore) Hero() dependency.Hero                       { return ms.content }
func (ms *MYSQLStore) Campaigns() dependency.Campaigns             { return ms.campaignStore }
func (ms *MYSQLStore) Archive() dependency.Archive                 { return ms.content }
func (ms *MYSQLStore) Media() dependency.Media                     { return ms.content }
func (ms *MYSQLStore) Library() dependency.Library                 { return ms.libraryStore }
func (ms *MYSQLStore) TechCardFiles() dependency.TechCardFiles     { return ms.techCardFiles }
func (ms *MYSQLStore) Settings() dependency.Settings               { return ms.settingsStore }
func (ms *MYSQLStore) Workshop() dependency.Workshop               { return ms.workshopStore }
func (ms *MYSQLStore) AI() dependency.AI                           { return ms.aiStore }
func (ms *MYSQLStore) Cache() dependency.Cache                     { return ms.settingsStore }
func (ms *MYSQLStore) Dictionary() dependency.Dictionary           { return ms.dictionaryStore }
func (ms *MYSQLStore) Mail() dependency.Mail                       { return ms.comm }
func (ms *MYSQLStore) Subscribers() dependency.Subscribers         { return ms.comm }
func (ms *MYSQLStore) Support() dependency.Support                 { return ms.supportStore }
func (ms *MYSQLStore) Admin() dependency.Admin                     { return ms.adminStore }
func (ms *MYSQLStore) Promo() dependency.Promo                     { return ms.promoStore }
func (ms *MYSQLStore) Language() dependency.Language               { return ms.langStore }
func (ms *MYSQLStore) Membership() dependency.Membership           { return ms.membershipStore }
func (ms *MYSQLStore) Models() dependency.Models                   { return ms.modelStore }
func (ms *MYSQLStore) Fittings() dependency.Fittings               { return ms.fittingStore }
func (ms *MYSQLStore) PatternObjects() dependency.PatternObjects   { return ms.patternObjectStore }
func (ms *MYSQLStore) PatternProjects() dependency.PatternProjects { return ms.patternProjectStore }
func (ms *MYSQLStore) Design() dependency.Design                   { return ms.designStore }
func (ms *MYSQLStore) Tasks() dependency.Tasks                     { return ms.taskStore }
func (ms *MYSQLStore) Files() dependency.Files                     { return ms.filesStore }
func (ms *MYSQLStore) Fulfillment() dependency.Fulfillment         { return ms.fulfillmentStore }
func (ms *MYSQLStore) TechCards() dependency.TechCards             { return ms.techCardStore }
func (ms *MYSQLStore) ProductionRuns() dependency.ProductionRuns   { return ms.productionRunStore }
func (ms *MYSQLStore) MaterialStock() dependency.MaterialStock     { return ms.materialStockStore }
func (ms *MYSQLStore) Accounting() dependency.Accounting           { return ms.accounting }
func (ms *MYSQLStore) Samples() dependency.Samples                 { return ms.sampleStore }
func (ms *MYSQLStore) StorefrontAccount() dependency.StorefrontAccount {
	return ms.accountStore
}

// ErrOrderItemsUpdated is re-exported from the order sub-package for backward compatibility.
var ErrOrderItemsUpdated = order.ErrOrderItemsUpdated

// ErrPaymentIntentAlreadyAssociated is re-exported from the order sub-package.
var ErrPaymentIntentAlreadyAssociated = order.ErrPaymentIntentAlreadyAssociated

// ValidStatusTransitions is re-exported from the order sub-package for backward compatibility.
var ValidStatusTransitions = order.ValidStatusTransitions

// ErrProductInOrders is re-exported from the product sub-package for backward compatibility.
var ErrProductInOrders = product.ErrProductInOrders

// dbCACertPEM returns the CA certificate PEM given through the environment, if any.
func dbCACertPEM() string {
	if pem := os.Getenv("MYSQL_TLS_CA_CERT"); pem != "" {
		return pem
	}
	return os.Getenv("db.CA_CERT")
}

// TenantStats returns the routing pool's counters (tenant_missing_ctx_total, USE switches).
func (ms *MYSQLStore) TenantStats() tenantdb.Stats {
	if ms == nil || ms.router == nil {
		return tenantdb.Stats{}
	}
	return ms.router.Stats()
}
