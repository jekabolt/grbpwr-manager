package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"time"

	"log/slog"

	"github.com/jekabolt/grbpwr-manager/config"
	"github.com/jekabolt/grbpwr-manager/internal/acctposting"
	"github.com/jekabolt/grbpwr-manager/internal/aftership"
	"github.com/jekabolt/grbpwr-manager/internal/aicap"
	"github.com/jekabolt/grbpwr-manager/internal/aiprov"
	"github.com/jekabolt/grbpwr-manager/internal/aiprov/anthropic"
	"github.com/jekabolt/grbpwr-manager/internal/aiprov/endpoints"
	"github.com/jekabolt/grbpwr-manager/internal/aiprov/gemini"
	"github.com/jekabolt/grbpwr-manager/internal/aiprov/keyring"
	"github.com/jekabolt/grbpwr-manager/internal/aiprov/oaichat"
	"github.com/jekabolt/grbpwr-manager/internal/aiprov/oaiimages"
	"github.com/jekabolt/grbpwr-manager/internal/aiprov/reconcile"
	"github.com/jekabolt/grbpwr-manager/internal/aiprov/registry"
	"github.com/jekabolt/grbpwr-manager/internal/aiprov/router"
	"github.com/jekabolt/grbpwr-manager/internal/aiprov/runblob"
	bq "github.com/jekabolt/grbpwr-manager/internal/analytics/bigquery"
	"github.com/jekabolt/grbpwr-manager/internal/analytics/ga4"
	"github.com/jekabolt/grbpwr-manager/internal/analytics/ga4mp"
	"github.com/jekabolt/grbpwr-manager/internal/analytics/ga4sync"
	httpapi "github.com/jekabolt/grbpwr-manager/internal/api/http"
	"github.com/jekabolt/grbpwr-manager/internal/apisrv/admin"
	"github.com/jekabolt/grbpwr-manager/internal/apisrv/auth"
	"github.com/jekabolt/grbpwr-manager/internal/apisrv/frontend"
	"github.com/jekabolt/grbpwr-manager/internal/archivecleanup"
	"github.com/jekabolt/grbpwr-manager/internal/auth/pwhash"
	"github.com/jekabolt/grbpwr-manager/internal/bucket"
	"github.com/jekabolt/grbpwr-manager/internal/cache"
	"github.com/jekabolt/grbpwr-manager/internal/campaigndispatch"
	"github.com/jekabolt/grbpwr-manager/internal/circuitbreaker"
	"github.com/jekabolt/grbpwr-manager/internal/deliverysync"
	"github.com/jekabolt/grbpwr-manager/internal/dependency"
	"github.com/jekabolt/grbpwr-manager/internal/designgen"
	"github.com/jekabolt/grbpwr-manager/internal/dto"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/fal"
	"github.com/jekabolt/grbpwr-manager/internal/fileaccess"
	"github.com/jekabolt/grbpwr-manager/internal/fxsync"
	"github.com/jekabolt/grbpwr-manager/internal/health"
	"github.com/jekabolt/grbpwr-manager/internal/jpk"
	"github.com/jekabolt/grbpwr-manager/internal/libraryzip"
	"github.com/jekabolt/grbpwr-manager/internal/mail"
	"github.com/jekabolt/grbpwr-manager/internal/marketingaggregate"
	"github.com/jekabolt/grbpwr-manager/internal/openrouter"
	"github.com/jekabolt/grbpwr-manager/internal/opexmaterialize"
	"github.com/jekabolt/grbpwr-manager/internal/ordercleanup"
	"github.com/jekabolt/grbpwr-manager/internal/orimages"
	"github.com/jekabolt/grbpwr-manager/internal/patternaccess"
	"github.com/jekabolt/grbpwr-manager/internal/patterntoken"
	"github.com/jekabolt/grbpwr-manager/internal/payment/stripe"
	"github.com/jekabolt/grbpwr-manager/internal/platformauth/oauthflow"
	"github.com/jekabolt/grbpwr-manager/internal/platformmail"
	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
	"github.com/jekabolt/grbpwr-manager/internal/revalidation"
	"github.com/jekabolt/grbpwr-manager/internal/runpackaccess"
	"github.com/jekabolt/grbpwr-manager/internal/shippinglabel"
	"github.com/jekabolt/grbpwr-manager/internal/shopdomains"
	"github.com/jekabolt/grbpwr-manager/internal/shoppay"
	"github.com/jekabolt/grbpwr-manager/internal/stockreserve"
	"github.com/jekabolt/grbpwr-manager/internal/store"
	designstore "github.com/jekabolt/grbpwr-manager/internal/store/design"
	"github.com/jekabolt/grbpwr-manager/internal/storefrontcleanup"
	"github.com/jekabolt/grbpwr-manager/internal/stripereconcile"
	"github.com/jekabolt/grbpwr-manager/internal/taskarchive"
	"github.com/jekabolt/grbpwr-manager/internal/taskog"
	"github.com/jekabolt/grbpwr-manager/internal/taskremind"
	"github.com/jekabolt/grbpwr-manager/internal/teamfair"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
	"github.com/jekabolt/grbpwr-manager/internal/tenantbind"
	"github.com/jekabolt/grbpwr-manager/internal/tiermanagement"
)

var commitHash string

func getCommitHash() string {
	return commitHash
}

func SetCommitHash(hash string) {
	commitHash = hash
}

// App is the main application
type App struct {
	hs  *httpapi.Server
	db  dependency.Repository
	b   dependency.FileStore
	ma  dependency.Mailer
	cdw *campaigndispatch.Worker
	oc  *ordercleanup.Worker
	dsw *deliverysync.Worker
	sc  *storefrontcleanup.Worker
	acw *archivecleanup.Worker
	taw *taskarchive.Worker
	// trw mails task digests and due reminders (nil without the platform or when off).
	trw *taskremind.Worker
	// taskOG answers task link previews (nil without a base domain).
	taskOG *taskog.Service
	tm     *tiermanagement.Worker
	maw    *marketingaggregate.Worker
	om     *opexmaterialize.Worker
	ap     *acctposting.Worker
	sr     *stripereconcile.Worker
	fxw    *fxsync.Worker
	// sdw re-checks team shops' pending custom domains (X18-L5); nil without the Vercel provider.
	sdw *shopdomains.Worker
	// problems are boot faults that left a feature off without stopping the server; GET /statusz
	// lists them (noteProblem).
	problems []string
	// aiRecon fetches each provider's own daily cost report. Nil only when the explicit
	// AI_RECONCILE_ENABLED kill switch is off; it must stop before both the registry and DB.
	aiRecon *reconcile.Worker
	// aireg is the AI providers' live configuration (keys, enable switches, routes, breakers) and its
	// config_version poller. Built right after the DB and never nil after a successful boot: every
	// provider client's KeyFunc reads it.
	aireg *registry.Registry
	// runblob is the generation aggregator's adapter (B-27): built at boot; the image.generate route
	// pays pictures through its image transport (B-31), and no video purpose routes to it until G2
	// names one. Never nil after boot.
	runblob *runblob.Client
	// dgw is the DESIGN band generation worker. NIL WHENEVER DESIGN_GENERATION_ENABLED IS OFF:
	// a disabled feature is not a worker that ticks and finds nothing, it is a worker that was
	// never built — the queue it drains costs money to drain.
	dgw *designgen.Worker
	// dgs — подметальщик резервов, ЗЕРКАЛО dgw: он не nil ровно тогда, когда nil воркер.
	// Выключенная генерация обязана перестать ТРАТИТЬ, но не перестать УБИРАТЬ за собой: строки,
	// заведённые до выключения, иначе держат деньги дня до полуночи и не закрываются никогда.
	dgs  *designgen.Sweeper
	ga4w *ga4sync.Worker
	bqc  dependency.BQClient
	re   dependency.RevalidationService
	rm   *stockreserve.Manager
	// Stripe processors (live + test). Held so their in-process payment monitors
	// can be stopped on shutdown before the DB is closed.
	stripeMain *stripe.Processor
	stripeTest *stripe.Processor
	// adminS is retained so Stop can drain the admin server's in-flight async
	// storefront revalidations (best-effort Vercel calls) at shutdown.
	adminS *admin.Server
	// patternSvc is retained so Stop can flush its access-stat debounce while the DB
	// is still open.
	patternSvc *patternaccess.Service
	// runPackSvc is retained for the same reason: it debounces run-pack access stats.
	runPackSvc *runpackaccess.Service
	// fileLinkSvc is retained for the same reason again: the public file link debounces its
	// hit counters, and the flush writes rows — so it must stop while the DB is still open.
	fileLinkSvc *fileaccess.Service
	// frontendS/authS are retained so Stop can terminate their in-memory
	// rate-limiter cleanup goroutines (lifecycle discipline; they are singletons).
	frontendS *frontend.Server
	authS     *auth.Server
	c         *config.Config
	done      chan struct{}
	// stopping guards Stop so it runs exactly once, regardless of which path
	// triggers it: an OS signal, the listener-crash bridge (see Start), or the
	// boot-error cleanup in cmd/run.go. Without it, a second caller would panic
	// on close(a.done) (double close).
	stopping atomic.Bool

	// teamOne is team #1 (today's grbpwr database). The root ctx of Start and of Stop carries it,
	// so every boot step and worker that is not per-team yet runs on team #1.
	teamOne tenant.Team
	// platform is the control plane; nil with teams mode off (PLATFORM_MYSQL_DSN empty).
	platform *platformstore.Store
	// workerTeams is the live directory in teams mode and a static team #1 directory otherwise.
	workerTeams tenant.Directory
	// fair is the per-team bulkhead (X15, teams_fair.go); bg bounds team worker ticks of all
	// workers together.
	fair *teamfair.Edge
	bg   backgroundSlots
	// These stop the control-plane workers plus the delayed per-team board repair before DB close.
	stopTeamsMail     func()
	stopProvisioner   func()
	stopAIRollup      func()
	stopStorage       func() // X11: storage recount (teams_storage.go)
	stopDay30         func() // D3: day-30 purge and wipe (teams_day30.go)
	stopTaskBoardHeal func()
	shopPay           *shoppay.Service // X18-L3: team shops' Stripe (teams_shop_pay.go); nil = off
	shopMail          *mail.ShopMailer // X18-L7: team shops' customer mail (teams_shop_mail.go); nil = off
	// noShopSkipped names, in start order, the components shopGate skipped (no-shop installation).
	noShopSkipped []string
}

// New returns a new instance of App
func New(c *config.Config) *App {
	return &App{
		c:    c,
		done: make(chan struct{}),
	}
}

// Start starts the app
func (a *App) Start(ctx context.Context) error {
	var err error
	slog.Default().InfoContext(ctx, "starting product manager")

	// Team #1 on the root ctx before anything touches the database or starts a goroutine.
	if a.teamOne, err = a.teamOneFromConfig(); err != nil {
		return err
	}
	ctx = tenant.With(ctx, a.teamOne)

	a.db, err = store.New(ctx, a.c.DB)
	if err != nil {
		slog.Default().ErrorContext(ctx, "couldn't connect to mysql",
			slog.String("err", err.Error()),
		)
		return err
	}

	if err := a.startPlatform(ctx); err != nil {
		slog.Default().ErrorContext(ctx, "couldn't start teams mode",
			slog.String("err", err.Error()),
		)
		return err
	}

	// Background dictionary-revision poller (R9 versioned invalidation): every instance reloads its
	// in-memory merch dictionaries within DefaultDictionaryPollInterval of a colour/collection/tag/
	// country change made on any instance. ctx is app-lifetime, so it stops on shutdown.
	if mysqlStore, ok := a.db.(*store.MYSQLStore); ok {
		go cache.PollDictionaryRevisions(ctx, mysqlStore.Dictionary(), mysqlStore.Cache(), cache.DefaultDictionaryPollInterval, a.dictionaryPollTeams(ctx)...)
	}

	// ─── AI providers: the key registry every provider client reads its key through ───────────
	//
	// Right after the DB because the clients below are built with its KeyFuncs. A master key that
	// is set but malformed is a BOOT ERROR: the operator meant to encrypt, and running on with
	// every stored key unreadable would leave every provider keyless without saying why. An empty
	// one is not a boot error but nothing can be called: since B-33 the panel is the ONLY key
	// source and env keys are never read — ImportEnvKeys logs the one ERROR line that says so.
	aiKeyRing, err := keyring.New(a.c.AI.KeysMasterKey)
	if err != nil {
		slog.Default().ErrorContext(ctx, "invalid AI_KEYS_MASTER_KEY",
			slog.String("err", err.Error()),
		)
		return err
	}
	// The env values are handed over for ONE purpose: the boot import below. No KeyFunc reads them.
	a.aireg = registry.New(a.db.AI(), aiKeyRing, registry.EnvKeys{
		OpenRouter:       a.c.OpenRouter.APIKey,
		OpenRouterImages: a.c.OpenRouterImages.APIKey,
		Fal:              a.c.Fal.APIKey,
	}, registry.WithPin(a.aiConfigPin())) // teams mode on: team #1's AI config whatever ctx asks (teams_ai.go); off: identity
	// B-33: a key still living in an env variable is moved into the panel here, ONCE, BEFORE the
	// first Reload — a value whose panel slot is empty is sealed and stored as if an admin had
	// pasted it, so the boot snapshot already carries it and a deployment that kept its keys in env
	// never serves a keyless request. After this boot the variables are dead weight the operator
	// deletes from the app spec (the log line per import says which). A store error here is a
	// boot error for the same reason the Reload's is.
	if _, err = a.aireg.ImportEnvKeys(ctx); err != nil {
		slog.Default().ErrorContext(ctx, "couldn't import the env AI provider keys into the panel",
			slog.String("err", err.Error()),
		)
		return err
	}
	// The first reload is the boot log (one line per provider: enabled, key source, last4 — never
	// the key). A failure here is a boot error: automigrate has created the tables by now, so a
	// registry that cannot read them is a broken deploy, not a feature to degrade.
	if err = a.aireg.Reload(ctx); err != nil {
		slog.Default().ErrorContext(ctx, "couldn't load the AI provider configuration",
			slog.String("err", err.Error()),
		)
		return err
	}
	if err = a.aireg.Start(ctx); err != nil {
		slog.Default().ErrorContext(ctx, "couldn't start the AI provider registry poller",
			slog.String("err", err.Error()),
		)
		return err
	}
	// Every provider client reads its key through the registry: a key saved in the panel, or a
	// provider switched off there, reaches the next request without a redeploy. Set on the config
	// itself, ONCE, so every constructor below — fal.New is called three times — gets the hook and
	// a fourth one added later cannot forget it. The images client's func is the same openrouter
	// answer (one row, one stored key; no env fallback since B-33) under its own name.
	a.c.OpenRouter.KeyFunc = a.aireg.KeyFunc(entity.AIProviderOpenRouter)
	a.c.OpenRouterImages.KeyFunc = a.aireg.OpenRouterImagesKeyFunc()
	a.c.Fal.KeyFunc = a.aireg.KeyFunc(entity.AIProviderFal)
	var reconcileAfterAdminKeySave func(context.Context, string)
	if a.shopGate(ctx, "aireconcile") && a.c.AIReconcile.Enabled {
		// The registry is the one key policy: AdminKey for openai/anthropic/fal, and the
		// enabled-gated KeyFunc result for openrouter. reconcile documents why they differ. It is
		// also the zone (design_settings.budget_timezone) whose midnights close OpenRouter's days,
		// and the store keeps both their numbers and OpenRouter's base across restarts (B-30).
		// Teams: aiRecon stays on the root ctx = team #1. The provider's daily number is ACCOUNT-WIDE
		// (every team spends on the owner's keys), while team #1's ledger is only team #1's share; the
		// other teams' shares are in their own databases and in the console's spend rollup.
		a.aiRecon = reconcile.New(a.c.AIReconcile, a.db.AI(), a.db.AI(), a.aireg)
		reconcileAfterAdminKeySave = func(ctx context.Context, provider string) {
			if err := a.aiRecon.RunNow(ctx, provider); err != nil {
				slog.Default().WarnContext(ctx, "AI cost reconciliation after admin-key save failed",
					slog.String("provider", provider), slog.String("err", err.Error()))
			}
		}
	}

	// House gross-margin target into the cache: every tech-card costing read resolves an effective
	// target against it, so it is loaded once here rather than queried per read (UpsertAlertSettings
	// refreshes it). A failure leaves the built-in default until the cache retries (MarkPartial) — a costing tab that shows the
	// default target is fine; refusing to boot over it is not.
	if t, err := a.db.Metrics().GetAlertThresholds(ctx); err != nil {
		slog.Default().WarnContext(ctx, "can't load house target margin; using the built-in default until a retry",
			slog.String("err", err.Error()))
		cache.MarkPartial(ctx)
	} else {
		cache.SetTargetMarginPct(ctx, t.TargetMarginPct)
	}

	if a.shopGate(ctx, "marketingaggregate") {
		a.maw = marketingaggregate.New(&a.c.MarketingAggregate, a.db)
		if err = a.maw.Start(ctx); err != nil {
			slog.Default().ErrorContext(ctx, "couldn't start marketing aggregate worker",
				slog.String("err", err.Error()),
			)
			return err
		}
	}

	// No shop: the tenant outbox is never written and never drained (noShopMailer). Admin sign-in
	// letters are platform mail and go on.
	if a.shopGate(ctx, "mail") {
		a.ma, err = mail.New(&a.c.Mailer, a.db.Mail(), a.db.StorefrontAccount())
		if err != nil {
			slog.Default().ErrorContext(ctx, "couldn't connect to mailer",
				slog.String("err", err.Error()),
			)
			return err
		}
		err = a.ma.Start(ctx)
		if err != nil {
			slog.Default().ErrorContext(ctx, "couldn't start mailer worker",
				slog.String("err", err.Error()),
			)
			return err
		}
	} else {
		a.ma = noShopMailer{}
	}
	// Team-shop customer mail (X18-L7, teams_shop_mail.go): in teams mode a team shop's sign-in and
	// order letters go to the shop lane, never out as the storefront; missing platform mail config
	// leaves the lane off with a /statusz problem.
	if a.shopGate(ctx, "shopmail") {
		a.ma = a.withShopMail(ctx, a.ma)
	}

	if a.shopGate(ctx, "campaigndispatch") {
		a.cdw, err = campaigndispatch.New(&a.c.CampaignDispatch, a.db, a.ma)
		if err != nil {
			slog.Default().ErrorContext(ctx, "couldn't construct campaign dispatch worker",
				slog.String("err", err.Error()),
			)
			return err
		}
		if err = a.cdw.Start(ctx); err != nil {
			slog.Default().ErrorContext(ctx, "couldn't start campaign dispatch worker",
				slog.String("err", err.Error()),
			)
			return err
		}
	}

	// Storefront checkout holds (the storefront team's and the team shops' checkouts).
	var reservationMgr *stockreserve.Manager
	// reservations is the same manager as the interface admin and order cleanup take. Assigned only
	// when non-nil: a nil *Manager inside the interface would pass their nil checks and panic.
	var reservations dependency.StockReservationManager
	if a.shopGate(ctx, "stockreserve") {
		reservationMgr = stockreserve.NewDefaultManager()
		a.rm = reservationMgr
		reservations = reservationMgr
	}
	// NOTE: the order cleanup worker is created later, after the Stripe
	// processors exist, so its safety-net expiry can verify payment with Stripe.

	if a.shopGate(ctx, "storefrontcleanup") {
		a.sc = storefrontcleanup.New(&a.c.StorefrontCleanup, a.db)
		if err = a.sc.Start(ctx); err != nil {
			slog.Default().ErrorContext(ctx, "couldn't start storefront cleanup worker",
				slog.String("err", err.Error()),
			)
			return err
		}
	}

	if a.shopGate(ctx, "tiermanagement") {
		a.tm = tiermanagement.New(&a.c.TierManagement, a.db, a.ma)
		if err = a.tm.Start(ctx); err != nil {
			slog.Default().ErrorContext(ctx, "couldn't start tier management worker",
				slog.String("err", err.Error()),
			)
			return err
		}
	}

	if err := a.initWorkerTeams(); err != nil {
		return err
	}
	a.startShopMail(ctx)
	// The immediate legacy repair in store.New has already run for team #1. This second pass waits
	// past rolling-deploy overlap and visits every active team without extending the boot path.
	a.stopTaskBoardHeal = a.startDelayedTaskBoardHeal(ctx)

	// Keep DONE bounded without inventing a second archive implementation: the worker discovers
	// cards from status history, then calls the same task store ArchiveTask path as the admin RPC.
	if a.shopGate(ctx, "taskarchive") {
		a.taw = taskarchive.New(&a.c.TaskAutoArchive, a.db.Tasks())
		a.taw.SetTeamLoop(a.workerTeamLoop("taskarchive", activeTeams))
		if err = a.taw.Start(ctx); err != nil {
			slog.Default().ErrorContext(ctx, "couldn't start task auto-archive worker",
				slog.String("err", err.Error()),
			)
			return err
		}
	}

	if a.platform != nil && a.c.TaskRemind.Enabled {
		trw, err := taskremind.New(a.c.TaskRemind, a.db.Tasks(), a.platform, a.c.Platform.BaseDomain)
		if err != nil {
			slog.Default().ErrorContext(ctx, "task reminders off", slog.String("err", err.Error()))
		} else {
			a.trw = trw
			a.trw.SetTeamLoop(a.workerTeamLoop("taskremind", activeTeams))
			a.trw.Start(context.WithoutCancel(ctx))
		}
	}

	cache.SetDefaultCurrency(a.c.Rates.BaseCurrency)

	// Start the OPEX materialiser AFTER the base currency is set: its startup tick folds each
	// recurring template to base via cache.GetBaseCurrency(), and a materialised opex_line is
	// insert-only (a wrong-base fold on the first tick would be permanent). Every other worker is
	// base-currency-independent, so this is the one ordering that matters here (infra-01).
	if a.shopGate(ctx, "opexmaterialize") {
		a.om = opexmaterialize.New(&a.c.OpexMaterialize, a.db)
		if err = a.om.Start(ctx); err != nil {
			slog.Default().ErrorContext(ctx, "couldn't start opex materialize worker",
				slog.String("err", err.Error()),
			)
			return err
		}
	}

	// Accounting posting worker. Gated (off unless ACCOUNTING_ENABLED): the outbox producers enqueue
	// events regardless, so enabling it later just drains the queue from the cutover. Started AFTER the
	// base currency is set (like opexmaterialize) — the whole ledger is EUR-native.
	if a.shopGate(ctx, "acctposting") && a.c.Accounting.Enabled {
		// Ship-from origin for the VAT resolver (phase 2, wave 1); not an accounting.* config key, so it
		// is derived from the shipping-label config here rather than bound via env (07 §7.1).
		a.c.Accounting.OriginCountry = a.c.ShippingLabel.ShipFromAddress().CountryISO2
		a.ap = acctposting.New(&a.c.Accounting, a.db)
		if err = a.ap.Start(ctx); err != nil {
			slog.Default().ErrorContext(ctx, "couldn't start accounting posting worker",
				slog.String("err", err.Error()),
			)
			return err
		}
	}

	// External FX-rate sync (ECB reference rates → costing_fx_rate). Gated: off unless enabled.
	// Wired AFTER the base currency is set (above): each fetch expresses rates relative to the
	// configured base via cache.GetBaseCurrency().
	if a.shopGate(ctx, "fxsync") && a.c.FxSync.Enabled {
		a.fxw = fxsync.New(&a.c.FxSync, a.db.TechCards())
		a.fxw.SetTeamLoop(a.workerTeamLoop("fxsync", activeTeams))
		if err = a.fxw.Start(ctx); err != nil {
			slog.Default().ErrorContext(ctx, "couldn't start fx sync worker",
				slog.String("err", err.Error()),
			)
			return err
		}
	}
	if a.aiRecon != nil {
		if err = a.aiRecon.Start(ctx); err != nil {
			slog.Default().ErrorContext(ctx, "couldn't start AI cost reconciliation worker",
				slog.String("err", err.Error()),
			)
			return err
		}
	}

	// Write validation must know which hosts are OURS before any pattern url can be
	// stored: dto is fail-closed and rejects every pattern url until this is configured
	// (it cannot import bucket — dependency imports dto — so the hosts are pushed in).
	//
	// Read-only hosts (BUCKET_S3_READONLY_HOSTS, lane B8) are admitted as REFERENCES too: a copied
	// row keeps its legacy pattern url and must stay savable. Being referenceable is a read
	// question; nothing is ever deleted or overwritten there (bucket.DeleteObjects refuses it).
	a.c.Bucket.TeamsMode = a.c.Platform.Enabled()
	dto.SetManagedPatternHosts(append(bucket.ManagedHosts(&a.c.Bucket), bucket.ReadOnlyHosts(&a.c.Bucket)...)...)
	if hosts := bucket.ReadOnlyHosts(&a.c.Bucket); len(hosts) > 0 {
		slog.Default().InfoContext(ctx, "bucket read-only hosts admitted",
			slog.String("hosts", strings.Join(hosts, ",")), slog.Bool("team_one_only", a.c.Bucket.TeamsMode))
	}

	a.b, err = bucket.New(&a.c.Bucket, a.db.Media())
	if err != nil {
		slog.Default().ErrorContext(ctx, "couldn't init bucket",
			slog.String("err", err.Error()),
		)
		return fmt.Errorf("cannot init bucket %v", err.Error())
	}
	if a.platform != nil {
		a.b.(*bucket.Bucket).UseTeamLookup(a.platform.TeamByIDUncached)
	}
	// HEIC is optional: warn at boot if libheif can't be loaded so the gap is visible
	// immediately, but do not fail startup — non-HEIC uploads and everything else
	// still work.
	if herr := bucket.HEICAvailable(); herr != nil {
		slog.Default().WarnContext(ctx, "libheif unavailable; HEIC image uploads will fail (other uploads unaffected)",
			slog.String("err", herr.Error()),
		)
	}

	// Tech-card archive cleanup. It lives HERE rather than beside the other cleanup workers
	// above because this is the first line at which both of its dependencies exist: it is the
	// only cleanup worker that talks to the bucket as well as the DB.
	//
	// Nil config on purpose: neither knob is worth an operator's attention. The retention window
	// is an owner decision that already has exactly one home (bucket.ArchiveRetention), and an
	// hourly sweep of two folders needs no tuning — so there is no archive_cleanup section in
	// config, and no second place for seven days to be true.
	if a.shopGate(ctx, "archivecleanup") {
		a.acw = archivecleanup.New(nil, a.db, a.b)
		a.acw.SetTeamLoop(a.workerTeamLoop("archivecleanup", activeAndSuspendedTeams))
		if err = a.acw.Start(ctx); err != nil {
			slog.Default().ErrorContext(ctx, "couldn't start archive cleanup worker",
				slog.String("err", err.Error()),
			)
			return err
		}
	}

	authS, err := auth.New(&a.c.Auth, a.db.Admin())
	if err != nil {
		slog.Default().ErrorContext(ctx, "failed create new auth server",
			slog.String("err", err.Error()),
		)
		return err
	}
	a.authS = authS

	// Both processors stay nil on a no-shop installation, as for a disabled processor: the API
	// answers payment-unavailable and nothing below starts a monitor.
	var stripeMain, stripeTest dependency.Invoicer
	if a.shopGate(ctx, "stripe") {
		stripeMain, err = newStripeProcessor(ctx, &a.c.StripePayment, a.db, a.ma, entity.CARD)
		if err != nil {
			slog.Default().ErrorContext(ctx, "failed create new stripe processor",
				slog.String("err", err.Error()),
			)
			return err
		}

		stripeTest, err = newStripeProcessor(ctx, &a.c.StripePaymentTest, a.db, a.ma, entity.CARD_TEST)
		if err != nil {
			slog.Default().ErrorContext(ctx, "failed create new stripe processor",
				slog.String("err", err.Error()),
			)
			return err
		}
	}

	// Hold the concrete processors so App.Stop can stop their in-process payment
	// monitors before the DB is closed.
	if p, ok := stripeMain.(*stripe.Processor); ok {
		a.stripeMain = p
	}
	if p, ok := stripeTest.(*stripe.Processor); ok {
		a.stripeTest = p
	}

	// Stripe reconciliation: clean orphaned pre-order PaymentIntents (main + test)
	var stripeCleaners []stripereconcile.PreOrderPICleaner
	if p, ok := stripeMain.(*stripe.Processor); ok {
		stripeCleaners = append(stripeCleaners, p)
	}
	if p, ok := stripeTest.(*stripe.Processor); ok {
		stripeCleaners = append(stripeCleaners, p)
	}
	if a.shopGate(ctx, "stripereconcile") && a.c.StripeReconcile.Enabled && len(stripeCleaners) > 0 {
		a.sr = stripereconcile.New(&a.c.StripeReconcile, stripeCleaners...)
		if err = a.sr.Start(ctx); err != nil {
			slog.Default().ErrorContext(ctx, "couldn't start stripe reconcile worker",
				slog.String("err", err.Error()),
			)
			return err
		}
	}

	// Order cleanup safety-net: route expired card orders through the Stripe
	// processors so a succeeded-but-unrecorded payment is confirmed instead of
	// cancelled. Wired here so it can verify payment status with Stripe.
	expirer := &stripeOrderExpirer{repo: a.db}
	if p, ok := stripeMain.(*stripe.Processor); ok {
		expirer.main = p
	}
	if p, ok := stripeTest.(*stripe.Processor); ok {
		expirer.test = p
	}
	if a.shopGate(ctx, "ordercleanup") {
		a.oc = ordercleanup.New(&a.c.OrderCleanup, a.db, reservations, expirer)
		if err = a.oc.Start(ctx); err != nil {
			slog.Default().ErrorContext(ctx, "couldn't start order cleanup worker",
				slog.String("err", err.Error()),
			)
			return err
		}
	}

	// Sendcloud label provider (carrier tracking-number + label generation); a disabled no-op when
	// no API keys are configured, so GenerateShippingLabel reports labels-not-configured and
	// operators keep entering tracking numbers manually. The ship-from (warehouse) origin is
	// stamped on every generated label.
	labelProvider := shippinglabel.New(&a.c.ShippingLabel)
	shipFrom := a.c.ShippingLabel.ShipFromAddress()
	if a.shopGate(ctx, "deliverysync") && a.c.DeliverySync.Enabled {
		// AfterShip tracker for the real delivery signal; a disabled no-op when no API key is
		// configured (delivery then falls back entirely to the per-carrier timer safety net).
		tracker := aftership.New(&a.c.AfterShip)
		a.dsw = deliverysync.New(&a.c.DeliverySync, a.db, tracker, a.ma)
		if err = a.dsw.Start(ctx); err != nil {
			slog.Default().ErrorContext(ctx, "couldn't start delivery sync worker",
				slog.String("err", err.Error()),
			)
			return err
		}
	}

	// Revalidation (Vercel ISR) is a non-critical, best-effort cache-freshness
	// side effect. If its client can't be constructed, log and continue with a
	// no-op revalidator instead of crash-looping the whole process — the
	// storefront/admin must still boot and serve.
	if !a.shopGate(ctx, "revalidation") {
		a.re = revalidation.NewDisabled()
	} else if rev, revErr := revalidation.New(ctx, &a.c.Revalidation); revErr != nil {
		slog.Default().WarnContext(ctx, "failed to create revalidation service; continuing with revalidation disabled",
			slog.String("err", revErr.Error()),
		)
		a.re = revalidation.NewDisabled()
	} else {
		a.re = rev
	}

	// GA4 Analytics integration. nil on a no-shop installation (buildHealthRegistry skips it).
	var ga4Client *ga4.Client
	if a.shopGate(ctx, "ga4") {
		ga4Client, err = ga4.NewClient(ctx, &a.c.GA4)
		if err != nil {
			slog.Default().ErrorContext(ctx, "failed create new ga4 client",
				slog.String("err", err.Error()),
			)
			return err
		}
	}

	// BigQuery client (optional — disabled when not configured). bq.NewClient answers (nil, nil)
	// when BigQuery is not configured; a.bqc is an interface, so that nil pointer is NOT stored —
	// a typed nil in the interface passes every `a.bqc != nil` check and panicked /statusz and
	// Stop with analytics off.
	if a.shopGate(ctx, "bigquery") {
		bqc, err := bq.NewClient(ctx, &a.c.BigQuery)
		if err != nil {
			slog.Default().ErrorContext(ctx, "failed to create bigquery client",
				slog.String("err", err.Error()),
			)
			return err
		}
		a.bqc = bigQueryClient(bqc)
	}

	// GA4 sync worker (only if GA4 is enabled)
	if a.shopGate(ctx, "ga4sync") && a.c.GA4.Enabled {
		if mysqlStore, ok := a.db.(*store.MYSQLStore); ok {
			a.ga4w = ga4sync.New(ga4Client, a.bqc, mysqlStore.GA4Data(), mysqlStore.BQCache(), mysqlStore.SyncStatus(), &a.c.GA4Sync)
			if err = a.ga4w.Start(ctx); err != nil {
				slog.Default().ErrorContext(ctx, "couldn't start ga4 sync worker",
					slog.String("err", err.Error()),
				)
				return err
			}
			slog.Default().InfoContext(ctx, "ga4 sync worker started")
		}
	}

	// GA4 Measurement Protocol client for server-side event tracking. A no-shop installation gets
	// a client with no configuration, which sends nothing.
	ga4mpClient := ga4mp.New(&ga4mp.Config{})
	if a.shopGate(ctx, "ga4mp") {
		ga4mpClient = ga4mp.New(&a.c.GA4MP)
	}

	if p, ok := stripeMain.(*stripe.Processor); ok {
		p.SetGA4MP(ga4mpClient)
	}
	if p, ok := stripeTest.(*stripe.Processor); ok {
		p.SetGA4MP(ga4mpClient)
	}

	// Password hasher for admin-account management RPCs. Hashes are self-describing
	// (salt + iterations stored inline), so this shares the auth service's config.
	adminPwHasher, err := pwhash.New(a.c.Auth.PasswordHasherSaltSize, a.c.Auth.PasswordHasherIterations)
	if err != nil {
		slog.Default().ErrorContext(ctx, "failed to create admin password hasher",
			slog.String("err", err.Error()),
		)
		return err
	}

	// OpenRouter chat client. Since B-18 it is the TRANSPORT the AI router calls for every chat
	// purpose routed to openrouter (aiOpsClient.Transport() — this very configuration: base URL, the
	// key read per request through the registry's KeyFunc wired above (a key stored in admin → AI
	// providers, else OPENROUTER_API_KEY), budget base, attribution headers) and the source of the
	// router's default slugs (admin.AIRouterDefaults: OPENROUTER_MODEL, _ANALYSIS, _IDEAS). With no
	// key from either source, or with openrouter switched off in the panel, the transport is passed
	// over and each door reports it as not configured.
	aiOpsClient := openrouter.New(a.c.OpenRouter)

	// ─── DESIGN band, generative half ─────────────────────────────────────────────────────────
	//
	// The image client is a SECOND OpenRouter client, not more options on the first: POST
	// /api/v1/images is a different endpoint with a different catalogue, and `openai/gpt-image-2`
	// is absent from the chat one entirely — no value of OPENROUTER_MODEL could reach it.
	//
	// Its retired-slug probe stands beside the chat client's for the reason that line exists at
	// all: a slug pulled from the provider's catalogue turns the feature into a 404 in a fifth of
	// a second, and the last time it happened here it was found weeks later, by a person pressing
	// a button. The probe returns immediately, refuses nothing, and stays silent when no key is
	// set — so an untouched deployment sees no new line.
	designImages := orimages.New(a.c.OpenRouterImages)
	// The per-run engines (PLAYGROUND phase 2) are one table, keyed off the client's own slug; every
	// slug in it is probed, since a person can pick any of them.
	// B-16: the Gemini / Seedream rows join the table (and the probe) only while their flag is on.
	designEngines := designgen.EngineTable(designImages.Model(), a.c.DesignGen.EngineFlags())
	designEngineSlugs := make([]string, 0, len(designEngines))
	for _, e := range designEngines {
		designEngineSlugs = append(designEngineSlugs, e.Slug)
	}
	// The client's own slug is probed even when it is not a row — it is still what every unnamed run
	// is drawn by.
	designImages.WarnIfModelsRetired(append(designEngineSlugs, designImages.Model())...)
	if len(designEngines) == 0 {
		// G-02 Codex 2: an OPENROUTER_MODEL_IMAGE the engine table has no row for offers no per-run
		// engine (its ratios, reference ceiling and price are unknown) — said once, at boot.
		slog.Default().WarnContext(ctx, "design generation: the image model is not in the engine table, "+
			"so no per-run engine is offered (no picker; params.image refused; unnamed runs reserve the "+
			"kind's own price)", slog.String("model", designImages.Model()),
			slog.String("flag", "OPENROUTER_MODEL_IMAGE"))
	}

	// The worker is GATED, and the gate means NOT CONSTRUCTED — the precedent is ACCOUNTING_ENABLED
	// above. An inert feature must not be a worker that wakes every few seconds to ask an empty
	// table for work it is not allowed to do; and the queue it drains is the one that spends the
	// owner's money, so "off" has to mean the code does not run at all.
	//
	// ⚠ THE HANDLER AND THIS WORKER SHIP TOGETHER OR NOT AT ALL. StartDesignRun without a worker
	// means every press of GENERATE creates a run that stays `pending` forever, holds its budget
	// reservation until midnight, and eventually kills the button with budget_exceeded for a
	// reason nobody can see.
	// Настройки воркера приходят из общего конфига, как у всех остальных компонентов. Раньше здесь
	// стоял designgen.ConfigFromEnv() — временный мост: секцию нельзя было завести, пока config/cfg.go
	// правил другой автор той же волны. Мост снят, чтения снова одно.
	//
	// Умолчания и инвариант «RunTimeout < ClaimLease» применяет сам designgen.New, поэтому
	// незаполненная секция здесь безопасна: очередь не сможет воскресить прогон, чей воркер
	// ещё жив и платит.
	designCfg := a.c.DesignGen
	// ⚠ NORMALISED BEFORE ANY FIELD OF IT IS READ: fields of it are read below, before designgen.New
	// would normalise it itself. Idempotent; New() applies it again.
	designgen.Normalize(&designCfg)
	// The worker resolves a frozen params.image against the same table the door checks it with — ONE
	// function, handed to both (B-13): the image.generate route's first model when it is a row the table
	// can default to, else the image client's env slug (a typo in the panel keeps the picker, with one
	// warning per slug). WarnIfModelsRetired above keeps probing the env table at boot.
	designCfg.Engines = designgen.EngineTableFunc(a.aireg, designImages.Model(), designCfg.EngineFlags())
	// The live 3D route as the door and the band see it (G-02; B-24: the panel's `threed` route): which
	// build options its head reads, what one build may book anywhere on the chain, and whether the door
	// is closed. The View of the SAME routed provider the worker is given below; wired only when the
	// worker exists.
	var designThreedView func() designgen.ThreedRouteView
	// PLAYGROUND phase 3: the extend / inpaint route objects, off the SAME fal config the worker's
	// Outpaint / Fill providers get, at the route row's model (B-24) — one function for the band, the
	// door and the reserve.
	var designFalRoutes func() map[string]designgen.FalRoute
	// B-32: the video route as the door and the worker read it — the panel's `video.generate` head
	// row's Kling slug and RUNBLOB_VIDEO_CEILING_USD per clip; wired only when the worker exists.
	var designVideoRoute func() designgen.VideoRoute

	// ─── THE AI LEDGER (B-07): one ai_usage_event row per physical provider call, opened BEFORE
	// the call. Built in BOTH branches below: the worker books every call it pays for and sweeps
	// stale `dispatching` rows on its tick; with generation off, the reserve sweeper does the sweep.
	//
	// The day key is the organisation's day (design_settings.budget_timezone) AS THE REGISTRY
	// CURRENTLY KNOWS IT: its snapshot carries the zone and its poller refreshes it every minute
	// (B-09), so a zone edited in the admin reaches the ledger without a redeploy. "" (no snapshot
	// yet — the boot Reload failed) falls back to the default zone, never to a boot error: the ledger
	// is an observer of spend, and a missing bookkeeping setting must not keep the paid features down.
	aiLedger := aiprov.NewLedger(a.db.AI(), func() string {
		if tz := a.aireg.BudgetTimezone(); tz != "" {
			return tz
		}
		return entity.DefaultBudgetTimezone
	})
	slog.Default().InfoContext(ctx, "ai ledger: every design provider call is booked to ai_usage_event",
		slog.String("budget_timezone", a.aireg.BudgetTimezone()))
	// ─── THE TEAM'S MONTHLY AI CAP (teams-guard lane 3) — teams mode only ───────────────────────
	//
	// Every paid call of a capped team is gated at its ledger row (aiprov.Ledger.Open): at the cap →
	// refused before the wire; the row unwritable → refused (fail closed). Team #1 is hard-exempt
	// before the control-plane read (internal/aicap). Without teams mode there is one team, the
	// owner's, and no gate at all.
	if a.platform != nil {
		defCap, defLimited := a.c.Platform.AICapDefault()
		aiLedger.SetSpendCap(aicap.New(a.platform, defCap, defLimited).For)
		slog.Default().InfoContext(ctx, "ai cap: other teams' paid AI calls are capped per month",
			slog.String("default_usd", defCap.StringFixed(2)), slog.Bool("default_on", defLimited))
	}

	// ─── THE AI ROUTER (B-18): the chat door of every AI feature but the operations draft ─────────
	//
	// One route per purpose (admin → AI providers), read from the registry's live snapshot; the
	// candidates in order, a ledger row before every physical call, a fallback only where no money
	// moved. Every chat provider has its own transport; all direct-provider keys come only from the
	// live panel registry. An unnamed OpenRouter row keeps today's per-purpose env slug, while an
	// unnamed direct-provider row gets its priced provider default (admin.AIRouterDefaults).
	chatTransports := map[string]aiprov.Chatter{
		entity.AIProviderOpenRouter: aiOpsClient.Transport(),
		entity.AIProviderOpenAI: oaichat.New(oaichat.Config{
			Provider: entity.AIProviderOpenAI, BaseURL: endpoints.OpenAIAPIBase,
			Dialect: oaichat.DialectOpenAI, KeyFunc: a.aireg.KeyFunc(entity.AIProviderOpenAI),
			HTTPTimeout: aiprov.DefaultBudgetBase,
		}),
		entity.AIProviderApibost: oaichat.New(oaichat.Config{
			Provider: entity.AIProviderApibost, BaseURL: endpoints.ApibostAPIBase,
			Dialect: oaichat.DialectOpenAI, KeyFunc: a.aireg.KeyFunc(entity.AIProviderApibost),
			HTTPTimeout: aiprov.DefaultBudgetBase,
		}),
		entity.AIProviderAnthropic: anthropic.New(anthropic.Config{
			KeyFunc: a.aireg.KeyFunc(entity.AIProviderAnthropic), HTTPTimeout: aiprov.DefaultBudgetBase,
		}),
		entity.AIProviderGoogle: gemini.New(gemini.Config{
			KeyFunc: a.aireg.KeyFunc(entity.AIProviderGoogle), HTTPTimeout: aiprov.DefaultBudgetBase,
			Objects: a.b,
			KeyFromURL: func(rawURL string) (string, error) {
				return bucket.ManagedObjectKeyFromURL(&a.c.Bucket, rawURL)
			},
			OpenURL: a.bucketOpenURL(),
		}),
	}
	// runblob (B-27): the adapter beside the chat transports, with the panel's key. It is not a
	// chatter (a generation is not a completion). Its ONE caller today is the image transport the
	// designgen block below hands to the image.generate route (B-31: runblob.NewImages) — a picture is
	// paid there and the ledger books Submission.PriceUSD as the provider's own number; the video half
	// waits for the purpose G2 names. The one line below is how a deployment says the adapter is there
	// and whether its key is set — never the key.
	a.runblob = runblob.New(runblob.Config{
		KeyFunc: a.aireg.KeyFunc(entity.AIProviderRunblob), HTTPTimeout: aiprov.DefaultBudgetBase,
	})
	slog.Default().InfoContext(ctx, "runblob: adapter constructed; image.generate may route to it (B-31) and "+
		"video.generate routes to it (B-32, the playground's video tile)", slog.Bool("enabled", a.runblob.Enabled()))
	aiRouter := router.New(a.aireg, aiLedger,
		chatTransports,
		admin.AIRouterDefaults(aiOpsClient), aiOpsClient.CompletionBase())
	if bk, ok := a.b.(*bucket.Bucket); ok {
		aiRouter.SetURLSigner(bk.SignFileURL) // X13: a team's private pictures reach the provider signed
	}
	// ⚠ ДВА ЧИСЛА, КОТОРЫЕ ОДНАЖДЫ РАЗОШЛИСЬ МОЛЧА, ТЕПЕРЬ ГОВОРЯТСЯ ВСЛУХ ОДИН РАЗ ЗА ЗАГРУЗКУ.
	//
	// Лиза строки черновика идеи обязана переживать платную цепочку, а длину цепочки задают БАЗЫ
	// бюджета транспортов её кандидатов — OPENROUTER_HTTP_TIMEOUT у openrouter. Сойтись они больше не
	// могут: лизу считает store/design.HandlerLeaseFor ИЗ router.ChainBudget — потолок цепочки (два
	// вызова) по самой долгой из тех же баз (хендлер приносит её в DesignRunStart и ограничивает ею
	// вызов), поэтому отказывать на старте нечему.
	//
	// Строка стоит ради другого: утверждение «на бете переменная не задана» было ЗАМЕРОМ РУКАМИ на
	// платформе — спек беты в .gitignore, — и протух бы этот замер в ту минуту, когда переменную
	// поставят. Теперь тот же вопрос отвечается журналом живого процесса, без доступа к панели.
	slog.Default().InfoContext(ctx, "design idea draft: the paid call's budget base and the row's lease",
		slog.String("flag", "OPENROUTER_HTTP_TIMEOUT"),
		slog.Duration("completion_base", aiOpsClient.CompletionBase()),
		slog.Duration("chain_budget", aiRouter.ChainBudget(entity.AIPurposeDesignDraftIdea,
			entity.DesignDraftLongestAnswerCeiling())),
		slog.Duration("handler_lease", designstore.HandlerLeaseFor(aiRouter.ChainBudget(
			entity.AIPurposeDesignDraftIdea, entity.DesignDraftLongestAnswerCeiling()))),
	)
	// Ask the provider once, in the background, whether every slug the routes will call on
	// openrouter is still served. It returns immediately, refuses nothing and can only write a log
	// line — see WarnIfRetired. It is here because the alternative is how the last outage was found:
	// by a person pressing a button weeks later.
	aiOpsClient.WarnIfRetired(ctx, aiRouter.OpenRouterSlugs())

	if designCfg.Enabled {
		// ─── WHICH 3D ROUTE GETS PAID: THE PANEL'S `threed` ROUTE (B-24) ─────────────────────────
		//
		// Every fresh build pays the FIRST callable candidate of admin → AI providers → threed (fal —
		// the only 3D provider since 2026-09-29; it hosts Meshy's models — in position order; a row's
		// model is fal's slug); a candidate that failed without engaging hands the run to the next one
		// on a fresh attempt, an open breaker pauses the route. A route with no rows is fal at
		// FAL_MODEL_3D.
		//
		// The client is not asked for a key here. A route with no credentials refuses AT THE DOOR, in
		// words (PreflightKind → MissingCredential).
		threedFactories := map[string]func(model string) designgen.Provider{
			// fal at the row's slug: fal.New is a struct build, so a candidate per choice is cheap; the
			// row's model overrides FAL_MODEL_3D and nothing else of the fal config.
			designgen.ThreedProviderFal: func(model string) designgen.Provider {
				cfg := a.c.Fal
				if m := strings.TrimSpace(model); m != "" {
					cfg.Model3D = m
				}
				return designgen.NewFalThreedProvider(fal.New(cfg))
			},
		}
		routedThreed := designgen.NewRoutedThreedProvider(a.aireg, threedFactories, designCfg.ThreedPBR)
		designThreedView = routedThreed.View
		// ⚠ THE BOOT-TIME fal 3D PROVIDER IS CONSTRUCTED AND GOES TO Providers.Also (B-13, B-24). A job
		// fal ACCEPTED — under any route row, before any route edit — is paid and collectable for free
		// by fal only: the worker collects with the provider the accepted attempt names (the Threed
		// slot's own name is "threed", never an attempt row's). A fal locator carries the slug it was
		// bought at, so the env-slug fal client collects a build bought under any row's model.
		falThreedRoute := designgen.NewFalThreedProvider(fal.New(a.c.Fal))
		view := routedThreed.View()
		headProvider := ""
		if view.Head != nil {
			headProvider = view.Head.Provider
		}
		slog.Default().InfoContext(ctx, "design generation: 3D route = the panel's threed route (fal)",
			slog.String("route_head", headProvider),
			slog.Bool("pbr", designCfg.ThreedPBR), slog.String("pbr_flag", designgen.EnvThreedPBR))
		if view.Closed != "" {
			slog.Default().WarnContext(ctx, "design generation: the 3D door is closed — "+view.Closed)
		}

		// PLAYGROUND phase 3 — tile 9 (extend → fal outpaint) and tile 10's mask route (inpaint → fal
		// fill): the SAME FAL_KEY, their own slugs and tariffs. The slug is the route row's model
		// (admin → AI providers, image.extend / image.inpaint, B-24), else FAL_MODEL_OUTPAINT / FILL;
		// the worker reads the same expression (FalRouteModel) for extend / inpaint / cutout runs. A
		// tariff set without its units ceiling closes the kind at the door, in words.
		falRoutes := fal.New(a.c.Fal)
		designFalRoutes = designgen.FalRoutesFunc(a.aireg, a.c.Fal)
		designCfg.FalRouteModel = func(kind string) string { return designgen.FalRouteModel(a.aireg, kind) }
		bootFalRoutes := designFalRoutes()
		for _, kind := range []string{entity.DesignRunKindExtend, entity.DesignRunKindInpaint} {
			r := bootFalRoutes[kind]
			slog.Default().InfoContext(ctx, "design generation: fal route wired",
				slog.String("kind", kind), slog.String("model", r.Model),
				slog.String("reserve_usd", r.Ceiling.String()), slog.Bool("bounded", r.Bounded))
			if !r.Bounded {
				slog.Default().WarnContext(ctx, "design generation: the "+kind+" door is closed — "+r.Unbounded)
			}
		}

		// B-32 — the video route: runblob's Kling image-to-video over the adapter built above (the
		// panel's key), the slug off the `video.generate` route row, the reserve off the config.
		designVideoRoute = designgen.VideoRouteFunc(a.aireg, designCfg.VideoCeiling())
		{
			r := designVideoRoute()
			slog.Default().InfoContext(ctx, "design generation: video route wired (runblob kling image-to-video)",
				slog.String("model", r.Model), slog.String("reserve_usd", r.CeilingUSD.String()),
				slog.String("knob", designgen.EnvVideoCeilingUSD), slog.Bool("keyed", a.runblob.Enabled()))
		}

		// B-25/B-26 (commit H) — OpenAI-shaped image transports for openai and apibost:
		// /images/generations, or /images/edits when a run carries references (read through the bucket,
		// host-checked, as the gemini chat transport reads them). The panel's key per request; the
		// ledger prices their pictures by the catalogue (neither provider states a price).
		oaiImagesFor := func(provider, base string) *oaiimages.Client {
			return oaiimages.New(oaiimages.Config{
				Provider: provider, BaseURL: base, KeyFunc: a.aireg.KeyFunc(provider), DefaultSlug: "gpt-image-2",
				Objects: a.b,
				KeyFromURL: func(rawURL string) (string, error) {
					return bucket.ManagedObjectKeyFromURL(&a.c.Bucket, rawURL)
				},
				OpenURL: a.bucketOpenURL(),
			})
		}

		a.dgw, err = designgen.New(&designCfg, a.db, a.b, designgen.Providers{
			// flat, render, recolor, pattern and freeform — the raster route. They differ by prompt and
			// by which pictures go into which paid call, both of which live inside designgen. Since B-13
			// the slot is the ROUTE (admin → AI providers, image.generate): each pass pays one
			// candidate of it, a candidate that failed without money moving hands the run to the next
			// one on a fresh attempt. Transports: openrouter (the env default) and runblob (B-31: Nano
			// Banana and the Kling photo endpoints through the panel's key — submit, free poll, download;
			// the ledger takes runblob's own submit price as cost_source provider), and fal (H3: any fal
			// endpoint id on the row, FAL_MODEL_IMAGE when it names none — the SAME fal client as the
			// extend / inpaint routes; booked units × the catalogue's per-call price as cost_source table,
			// else unpriced).
			Image: designgen.NewRoutedImageProvider(a.aireg,
				map[string]designgen.ImageTransport{
					entity.AIProviderOpenRouter: designImages,
					entity.AIProviderRunblob:    runblob.NewImages(a.runblob),
					entity.AIProviderFal:        fal.NewImages(falRoutes),
					entity.AIProviderOpenAI:     oaiImagesFor(entity.AIProviderOpenAI, endpoints.OpenAIAPIBase),
					entity.AIProviderApibost:    oaiImagesFor(entity.AIProviderApibost, endpoints.ApibostAPIBase),
				}, designImages.Model()),
			// threed — the panel's `threed` route (B-24): fal.ai's queue, reached DIRECTLY because
			// OpenRouter has no 3D modality to route to. A fal row with no model asks for FAL_MODEL_3D /
			// fal.DefaultModel3D, today `meshy/v7/multi-image-to-3d`.
			Threed: routedThreed,
			// cutout — background removal, the SAME fal client and the SAME FAL_KEY as the 3D
			// route, and a different slug (FAL_MODEL_CUTOUT / fal.DefaultModelCutout, today
			// `fal-ai/birefnet/v2`) with a tariff of its own (FAL_UNIT_USD_CUTOUT). It is a route
			// rather than a fifth kind on Image because it is a different paid endpoint with a
			// different unit of money — and because it sends no words at all.
			Cutout: designgen.NewFalCutoutProvider(fal.New(a.c.Fal)),
			// extend — tile 9 «Extend Image», fal's outpaint route (FAL_MODEL_OUTPAINT, default
			// fal-ai/flux-2-pro/outpaint; fallback fal-ai/bria/expand).
			Outpaint: designgen.NewFalOutpaintProvider(falRoutes),
			// inpaint — tile 10's mask route, fal's fill route (FAL_MODEL_FILL, default
			// fal-ai/flux-pro/v1/fill); the composite goes through OUR mask only.
			Fill: designgen.NewFalFillProvider(falRoutes),
			// video — the playground's «Image to Video» tile (B-32): runblob's Kling image-to-video, paid
			// on the panel's runblob key, priced by runblob at submit, one clip per run.
			Video: designgen.NewVideoProvider(a.runblob, designVideoRoute),
			// The boot-time fal 3D provider — never chosen for a fresh run, kept so it collects what it
			// accepted, whatever the route says now (see above).
			Also: []designgen.Provider{falThreedRoute},
		}, designgen.WithLedger(aiLedger))
		if err != nil {
			slog.Default().ErrorContext(ctx, "couldn't construct design generation worker",
				slog.String("err", err.Error()),
			)
			return err
		}
		a.wireDesignTeams() // teams mode on: one tick per active team with `ai` on (teams_ai.go)
		// Lane 3: a team at its monthly AI cap opens no attempt.
		a.dgw.SetAICapGate(aiLedger.CheckCap)
		if bk, ok := a.b.(*bucket.Bucket); ok {
			a.dgw.SetStorageGate(bk.StorageRoom) // X11: a full team never pays (no-op until the meter is on)
			a.dgw.SetURLSigner(bk.SignFileURL)   // X13: References of a team's private files go out signed
		}
		if err = a.dgw.Start(ctx); err != nil {
			slog.Default().ErrorContext(ctx, "couldn't start design generation worker",
				slog.String("err", err.Error()),
			)
			return err
		}
	} else {
		// ВЫКЛЮЧЕНО — ЗНАЧИТ НЕ ТРАТИТ, А НЕ «НЕ УБИРАЕТ». Воркер выше не построен вовсе, и вместе
		// с очередью замолкает ReviveExpiredRuns — единственный путь, которым брошенная и
		// отменённая строка доходит до терминала и ОТПУСКАЕТ РЕЗЕРВ. Без этой ветки выключение
		// флага деплоем оставляет сирот с занятыми деньгами дня, и снять их некому никогда.
		//
		// Подметальщик не получает ни одного провайдера: потратить он не может физически.
		//
		// WithRunTimeout: the ledger sweep cuts where the worker's does (RunTimeout + finish slack) —
		// on a rolling enabled→disabled deploy the old instance may still be inside a paid call whose
		// row this one would otherwise call `unknown` (Codex A4 #4). designCfg is Normalize()d above.
		a.dgs, err = designgen.NewSweeper(a.db, designgen.WithLedger(aiLedger),
			designgen.WithRunTimeout(designCfg.RunTimeout))
		if err != nil {
			slog.Default().ErrorContext(ctx, "couldn't construct design reserve sweeper",
				slog.String("err", err.Error()),
			)
			return err
		}
		a.wireDesignTeams() // teams mode on: every listed team is swept, suspended included (teams_ai.go)
		if err = a.dgs.Start(ctx); err != nil {
			slog.Default().ErrorContext(ctx, "couldn't start design reserve sweeper",
				slog.String("err", err.Error()),
			)
			return err
		}
	}

	adminS, err := admin.New(a.db, a.b, a.ma, stripeMain, stripeTest, a.re, reservations, ga4mpClient, adminPwHasher, labelProvider, shipFrom, a.c.Security.HeroEmbedAllowedHosts, a.c.Mailer.TestRecipients, jpk.Taxpayer{
		NIP:       a.c.JPK.NIP,
		FullName:  a.c.JPK.FullName,
		Email:     a.c.JPK.Email,
		Phone:     a.c.JPK.Phone,
		TaxOffice: a.c.JPK.TaxOffice,
	}, a.c.Accounting.NormalLossRate())
	if err != nil {
		slog.Default().ErrorContext(ctx, "failed to create admin server",
			slog.String("err", err.Error()),
		)
		return err
	}
	adminS.SetAdminAuthInvalidator(authS.InvalidateAdminAccount)
	adminS.SetPatternProjectRevisionLimit(a.c.PatternProjects.RevisionLimit)
	// THE PAID HANDLERS READ THE SAME FLAG THE WORKER WAS GATED ON, AND FROM THE SAME VALUE.
	//
	// Not from a second os.Getenv, and not from a copy of the string: the two are one decision.
	// Diverging gives exactly two states, each worse than "off" — StartDesignRun open with no
	// worker leaves every paid run in `pending` until midnight, holding its reservation; a worker
	// up with the handler closed is a loop polling a queue nothing can enqueue into.
	adminS.SetDesignGenerationEnabled(designCfg.Enabled)
	// AND THE DOOR GETS THE WORKER'S OWN PRE-FLIGHT, not a second opinion about it.
	//
	// StartDesignRun reserves money the moment it files a row. A run whose route is unwired, whose
	// key is missing, or whose output the media store cannot keep would be accepted, hold the
	// reservation, and be failed by the very first pass — once per click. PreflightKind is the same
	// call that pass makes, on the same providers and the same sink, so the door refuses exactly
	// what the worker would refuse for free, and stops refusing by itself the day the sink learns
	// the type. Wired only when the worker exists; without it the flag above has already closed
	// every paid verb.
	if a.dgw != nil {
		adminS.SetDesignKindGate(a.dgw.PreflightKind)
	}
	if bk, ok := a.b.(*bucket.Bucket); ok {
		adminS.SetStorageRoom(bk.StorageRoom) // X11: no-op until the meter is on (teams mode)
	}
	adminS.SetAICapCheck(aiLedger.CheckCap) // lane 3: a design run is refused at the door at the cap
	if designThreedView != nil {
		adminS.SetDesignThreedRoute(designThreedView)
	}
	if designFalRoutes != nil {
		adminS.SetDesignFalRoutes(designFalRoutes)
	}
	if designVideoRoute != nil {
		adminS.SetDesignVideoRoute(designVideoRoute)
	}
	// The engine table the worker resolves params.image with (designCfg.Engines above — the SAME
	// function): the door validates and prices against it, the band advertises it. A table, not a
	// gate — it spends nothing, and the money flag above has already closed every paid verb when it
	// is off.
	adminS.SetDesignEngines(designCfg.Engines)
	adminS.SetDesignImageRunCap(designCfg.ImageRunCap)
	// admin → AI providers: the SAME registry every client reads its key through (a write reloads it
	// here at once) and the SAME ring it opens stored keys with (a key sealed by another master would
	// read back "unreadable").
	// admin → the chat doors: the router built above, next to the registry and the ledger.
	adminS.SetAIRouter(aiRouter)
	adminS.SetAIProviders(admin.AIProvidersWiring{
		Registry:  a.aireg,
		KeyRing:   aiKeyRing,
		Reconcile: reconcileAfterAdminKeySave,
	})
	a.adminS = adminS

	// FrontendService is built on every installation: without a storefront team (no shop) it serves
	// team shops only (teams mode; the edge refuses a call that names no shop), has no env Stripe and
	// needs no legacy STOREFRONT_AUTH_* keys (team-shop customers sign in with keys from
	// STOREFRONT_AUTH_SHOP_MASTER). With a storefront team a bad STOREFRONT_AUTH_* still stops boot.
	var frontendS *frontend.Server
	if a.shopGate(ctx, "storefront") {
		if a.c.Platform.NoShop() {
			frontendS = frontend.NewTeamShops(a.db, a.ma, stripeMain, stripeTest, a.re, reservationMgr, &a.c.StorefrontAuth)
		} else if frontendS, err = frontend.New(a.db, a.ma, stripeMain, stripeTest, a.re, reservationMgr, &a.c.StorefrontAuth); err != nil {
			slog.Default().ErrorContext(ctx, "failed create frontend server",
				slog.String("err", err.Error()),
			)
			return err
		}
	}
	a.frontendS = frontendS
	adminS.SetNoShop(a.c.Platform.NoShop())

	// start API server
	a.c.HTTP.CommitHash = getCommitHash()
	a.hs = httpapi.New(&a.c.HTTP)
	a.hs.SetNoShop(a.c.Platform.NoShop())
	// Team shops are served whenever a storefront API exists in teams mode, with or without a
	// storefront team.
	a.hs.SetTeamShops(frontendS != nil && a.platform != nil)
	a.hs.SetBudgetZone(a.aireg.BudgetTimezone)
	binder, err := tenantbind.NewCompat(a.teamOne)
	if err != nil {
		return err
	}
	a.hs.SetTenantBinder(binder)
	a.initTeamFair(ctx)
	// Public links carry their team signed in the token (patterntoken v2, lane X1): the edge binds
	// each /api/p|pv|rp|f request to that team. Same pepper as the link services below, which fail
	// the boot on an empty one.
	linkTokens, err := patterntoken.NewMinter(a.c.PatternToken.Pepper)
	if err != nil {
		return err
	}
	folderZipSvc, err := libraryzip.New(a.db.Library(), a.b, a.c.PatternToken.Pepper,
		strings.TrimRight(a.c.PatternToken.PublicBaseURL, "/"))
	if err != nil {
		return fmt.Errorf("create library folder zip service: %w", err)
	}
	a.hs.SetLibraryFolderZipHandler(folderZipSvc)
	adminS.SetLibraryFolderZipService(folderZipSvc)
	// Both public token formats carry a signed team. The edge tries the established pattern/file
	// format first, then the expiring folder-ZIP capability.
	binder.UseTokenTeams(func(token string) (int64, bool) {
		if teamID, ok := linkTokens.TokenTeam(token); ok {
			return teamID, true
		}
		return folderZipSvc.TokenTeam(token)
	})
	a.useSchemaGate(binder)
	if err := a.wireShops(ctx, binder, adminS, frontendS); err != nil {
		return err
	}
	if a.platform != nil {
		authS.SetPlatform(a.platform, a.c.Platform)
		adminS.SetPlatform(a.platform, a.c.Platform)
		a.startShopPay(ctx) // after SetPlatform: its changes redraw shops through adminS
		adminS.SetTeamOneCredentials(authS)
		a.hs.SetTeamLogoHandler(authS.TeamLogoHandler())
		a.hs.SetAvatarHandler(authS.AvatarHandler())
		if err := authS.OAuthConfigErr(); err != nil {
			return err
		}
		if h := authS.OAuthHandler(); h != nil {
			a.hs.SetOAuthHandler(h)
		}
		if h := authS.SignupChallengeHandler(); h != nil {
			a.hs.SetSignupChallengeHandler(h)
		}
		// Resend's delivery events for the platform letters (X6): mounted only with a signing secret.
		var platformEvents *platformmail.EventHandler
		if secret := strings.TrimSpace(a.c.Platform.MailWebhookSecret); secret != "" {
			h, err := platformmail.NewEventHandler(a.platform.DB(), secret)
			if err != nil {
				return err
			}
			platformEvents = h
			a.hs.SetPlatformMailHandler(h)
		} else {
			slog.Default().WarnContext(ctx, "teams: PLATFORM_MAIL_WEBHOOK_SECRET is empty; bounces and complaints are not recorded")
		}
		// The team shops' letters' events (X18-L7): over platform-mail and/or their own route.
		if err := a.mountShopMailEvents(ctx, platformEvents); err != nil {
			return err
		}
	}

	// Set up database health checker if store supports it
	if mysqlStore, ok := a.db.(*store.MYSQLStore); ok {
		healthChecker := httpapi.NewDatabaseHealthChecker(readinessPing(mysqlStore.Ping, a.platform))
		a.hs.SetHealthChecker(healthChecker)
	}

	// Set up Resend webhook handler (bounce/complaint suppression + list-unsubscribe).
	// No shop: none of the shop webhooks (Resend, Stripe, AfterShip) is built; the HTTP server
	// answers /api/webhooks/* with the fixed 503.
	shopWebhooks := a.shopGate(ctx, "webhooks")
	if shopWebhooks {
		webhookHandler, err := mail.NewWebhookHandler(a.db, a.c.Mailer.WebhookSecret, a.c.Mailer.UnsubscribePepper)
		if err != nil {
			slog.Default().ErrorContext(ctx, "failed to create webhook handler",
				slog.String("err", err.Error()),
			)
			return err
		}
		a.hs.SetWebhookHandler(webhookHandler)
	}

	// Tokenized pattern read path (Ф7): stable capability urls for private выкройки —
	// minted into admin responses (view_url/download_url) and printed QR codes, resolved
	// at /api/p/{token} into short-lived presigned origin urls. The same service serves
	// the card-level viewer manifest (/api/pv/{token}) behind the one-QR-per-fabric-scope
	// tech-pack print. Fails closed on a missing pepper (config.Validate guards it too,
	// with a friendlier message).
	patternSvc, err := patternaccess.New(a.db.PatternObjects(), a.db.TechCards(), a.b,
		a.c.PatternToken.Pepper, strings.TrimRight(a.c.PatternToken.PublicBaseURL, "/"))
	if err != nil {
		slog.Default().ErrorContext(ctx, "failed to create pattern access service",
			slog.String("err", err.Error()),
		)
		return err
	}
	a.patternSvc = patternSvc
	a.hs.SetPatternAccessHandler(patternSvc)
	a.hs.SetPatternViewerHandler(patternSvc.ManifestHandler())
	a.adminS.SetPatternURLService(patternSvc, strings.TrimRight(a.c.PatternToken.PublicBaseURL, "/"))
	a.adminS.SetTechCardFiles(a.db.TechCardFiles())

	// Публичный наряд на партию (/api/rp/{token}): та же капабилити-схема, что у вьюера выкроек,
	// на том же pepper — скоуп токена ('r') подписан вместе с id, поэтому один секрет обслуживает
	// три непересекающихся пространства идентичности и разделять его незачем. Свои бюджеты
	// rate-limit живут внутри сервиса: за наряд отвечает цех с одного NAT, а не админская вкладка.
	runPackSvc, err := runpackaccess.New(a.db.ProductionRuns(), a.db.TechCards(), a.c.PatternToken.Pepper)
	if err != nil {
		slog.Default().ErrorContext(ctx, "failed to create run pack access service",
			slog.String("err", err.Error()),
		)
		return err
	}
	a.runPackSvc = runPackSvc
	a.hs.SetRunPackHandler(runPackSvc.Handler())
	a.adminS.SetRunPackTokenService(runPackSvc)

	// Публичная ссылка на файл библиотеки (/api/f/{token}, Ф7): та же капабилити-схема и тот же
	// pepper — скоуп ('f') подписан вместе с id, поэтому один секрет обслуживает четыре
	// непересекающихся пространства идентичности. Base url нужен ЗДЕСЬ (в отличие от наряда):
	// ссылку копируют наружу, в мессенджер, и собрать её из origin панели нельзя. ACL объектов
	// бакета сервис не трогает никогда — публичность даёт маршрут, а не бакет.
	// `a.b` приезжает сюда дважды не по недосмотру: подписыватель и читатель — два РАЗНЫХ
	// узких интерфейса (Presigner и Reader), и то, что сегодня их удовлетворяет один бакет,
	// не повод давать маршруту весь FileStore целиком.
	fileLinkSvc, err := fileaccess.New(a.db.Files(), a.b, a.b,
		a.c.PatternToken.Pepper, strings.TrimRight(a.c.PatternToken.PublicBaseURL, "/"))
	if err != nil {
		slog.Default().ErrorContext(ctx, "failed to create file link service",
			slog.String("err", err.Error()),
		)
		return err
	}
	a.fileLinkSvc = fileLinkSvc
	a.hs.SetFileLinkHandler(fileLinkSvc.Handler())
	// Task link previews (/api/og/*): only where teams live under a base domain (lekalo); the og
	// tags name the team's page and this API's card picture, both derived from it.
	if bd := strings.TrimSpace(a.c.Platform.BaseDomain); bd != "" {
		a.taskOG = taskog.New(taskog.Config{BaseDomain: bd, APIBase: "https://api." + bd}, a.taskPreviewLookup)
		a.hs.SetTaskOGHandler(a.taskOG.Handler())
	}
	// The folder link (/api/fd/{token}, 0495) rides the same service: same minter, limiters and
	// stats loop; photos stream from the bucket through the route.
	fileLinkSvc.SetFolders(a.db.Library(), a.b)
	// «download all» on the folder page streams through the folder-ZIP service's writer.
	fileLinkSvc.SetFolderZip(folderZipSvc)
	a.hs.SetFolderLinkHandler(fileLinkSvc.FolderHandler())
	a.adminS.SetFileLinkService(fileLinkSvc)

	// Files-library upload (POST /api/files/upload). The only admin write that is not
	// a gRPC method — a file cannot fit inside one message — so it is wrapped here in
	// the admin authorization middleware by hand. That wrapping is the whole of its
	// authentication: without it the endpoint would be open, since the gRPC
	// interceptor never sees a plain HTTP route.
	a.hs.SetFileUploadHandler(authS.WithAdminAuthz(a.fair.HTTP(teamfair.Upload, a.adminS.FileUploadHandler())))
	// Перезаливка превью (POST /api/files/{id}/preview) — тот же случай и та же
	// ручная обёртка авторизацией: картинка приходит multipart-ом, мимо gRPC, а
	// значит мимо интерцептора, который проверяет права у всех остальных методов.
	a.hs.SetFilePreviewHandler(authS.WithAdminAuthz(a.fair.HTTP(teamfair.Upload, a.adminS.FilePreviewHandler())))
	// Импорт тех-карты архивом (POST /api/techcard-archive/upload) — третий и последний
	// админский write мимо gRPC: 256-мегабайтный ZIP в одно gRPC-сообщение не влезает. Та же
	// ручная обёртка авторизацией и по той же причине: интерцептор, проверяющий права у всех
	// остальных методов, простого HTTP-маршрута не видит вовсе. Сам маршрут дополнительно
	// требует tech_cards:write внутри хендлера — обёртка аутентифицирует, секцию решает он.
	a.hs.SetTechCardArchiveUploadHandler(authS.WithAdminAuthz(a.fair.HTTP(teamfair.Upload, a.adminS.TechCardArchiveUploadHandler())))
	// Direct upload (Safari 408 on big multipart POSTs): presign → the browser PUTs straight into
	// the bucket → one JSON complete per kind. Same admin chain + fair wrapper as the three uploads
	// above; each handler repeats its multipart twin's section check. The token key is derived from
	// the pattern-token pepper. The multipart routes stay: they are the fallback.
	if err := a.adminS.SetDirectUploadPepper(a.c.PatternToken.Pepper); err != nil {
		return fmt.Errorf("direct upload: %w", err)
	}
	a.hs.SetDirectUploadHandlers(httpapi.DirectUploadHandlers{
		Presign:                 authS.WithAdminAuthz(a.fair.HTTP(teamfair.Upload, a.adminS.DirectUploadPresignHandler())),
		FileComplete:            authS.WithAdminAuthz(a.fair.HTTP(teamfair.Upload, a.adminS.FileUploadCompleteHandler())),
		ContentImageComplete:    authS.WithAdminAuthz(a.fair.HTTP(teamfair.Upload, a.adminS.ContentImageCompleteHandler())),
		TechCardArchiveComplete: authS.WithAdminAuthz(a.fair.HTTP(teamfair.Upload, a.adminS.TechCardArchiveUploadCompleteHandler())),
	})
	// The content complete route answers an UploadContentImageResponse built outside the gRPC chain:
	// the gateway's private-file url signing is hung on it (a pass-through outside teams mode).
	a.adminS.SetResponseURLSigner(a.hs.SignFileURLsInResponse)
	// Authenticated file proxy (GET /api/files/proxy, lane V1): replaces the Vercel function
	// media-proxy for installations without functions. Same admin chain as the uploads; the bucket
	// decides which urls (managed hosts, the caller's team prefix). Not mounted when the file store is
	// not a *bucket.Bucket.
	if bk, ok := a.b.(*bucket.Bucket); ok {
		a.hs.SetFileProxyHandler(authS.WithAdminAuthz(admin.FileProxyHandler(bk.OpenProxyObject)))
		if a.c.Bucket.TeamsMode {
			a.hs.SetFileURLRewriter(bk) // X13: signed urls of private team files out, signatures cut off in
		}
	}

	// Stripe webhook: OPTIONAL real-time server-to-server payment confirmation.
	// When a signing secret is configured for a processor it delivers the fastest
	// (immediate push) confirmation, but it is not the sole mechanism: confirmation
	// is always backstopped by the in-process payment monitor, lazy
	// CheckForTransactions on order reads, and the ordercleanup safety-net worker.
	// So a deployment with no webhook secret (the current prod config — the secrets
	// in .do/app.yaml are blank) still confirms payments correctly, only with added
	// latency after a restart (up to one ordercleanup tick). Mounted only when at
	// least one processor has a signing secret; set the Stripe-dashboard signing
	// secrets in .do/app.yaml to enable the immediate path.
	var stripeProcs []*stripe.Processor
	if p, ok := stripeMain.(*stripe.Processor); ok {
		stripeProcs = append(stripeProcs, p)
	}
	if p, ok := stripeTest.(*stripe.Processor); ok {
		stripeProcs = append(stripeProcs, p)
	}
	if !shopWebhooks {
		// no shop: no Stripe webhook
	} else if stripeWebhook := stripe.NewWebhookHandler(stripeProcs...); stripeWebhook.Enabled() {
		a.hs.SetStripeWebhookHandler(stripeWebhook)
		slog.Default().InfoContext(ctx, "stripe webhook handler enabled")
	} else {
		slog.Default().InfoContext(ctx, "stripe webhook handler disabled (no signing secret configured)")
	}

	// AfterShip webhook: OPTIONAL real-time delivery confirmation. Mounted only when a signing
	// secret is configured; the delivery-sync worker's AfterShip poll reconciles anything the
	// webhook misses, and the per-carrier timer is the final safety net — so a blank secret still
	// auto-delivers, just without the immediate push.
	if !shopWebhooks {
		// no shop: no AfterShip webhook
	} else if aftershipWebhook := aftership.NewWebhookHandler(a.c.AfterShip.WebhookSecret, a.db, a.ma); aftershipWebhook.Enabled() {
		a.hs.SetAftershipWebhookHandler(aftershipWebhook)
		slog.Default().InfoContext(ctx, "aftership webhook handler enabled")
	} else {
		slog.Default().InfoContext(ctx, "aftership webhook handler disabled (no signing secret configured)")
	}

	// Operational status registry for the admin-gated GET /statusz endpoint.
	// Each worker implements health.Reporter (records last-success at the end of a
	// clean tick); the store provides DB pool stats; the GA4/BQ clients expose
	// their circuit-breaker state. nil entries (e.g. ga4 worker when GA4 is off)
	// are skipped so the endpoint reflects what is actually running.
	a.hs.SetHealthRegistry(a.buildHealthRegistry(ga4Client))

	if err = a.hs.Start(ctx, adminS, frontendS, authS); err != nil {
		slog.Default().ErrorContext(ctx, "cannot start http server")
		return err
	}

	if err := a.startTeamsWorkers(ctx); err != nil {
		slog.Default().ErrorContext(ctx, "couldn't start teams workers",
			slog.String("err", err.Error()),
		)
		return err
	}

	// Bridge an unexpected listener exit to a full shutdown. hs.Start is
	// non-blocking; if the HTTP server later stops on its own (fatal serve error,
	// a bind failure surfaced post-start), nothing else would notice and the
	// process would hang with live workers and a dead API. Watch hs.Done() and
	// tear the app down so Done() fires and cmd/run.go exits non-zero, letting the
	// platform restart the instance. During a normal shutdown a.Stop already ran,
	// so this call is a no-op via the stopping guard.
	go func() {
		<-a.hs.Done()
		slog.Default().ErrorContext(context.Background(), "http server exited unexpectedly; shutting down")
		a.Stop(context.Background())
	}()

	return nil
}

// Stop stops the application and waits for all services to exit.
// Shutdown order: drain the API server first (so no new request reaches a worker
// or the DB), then stop the workers, then close the database.
func (a *App) Stop(ctx context.Context) {
	// Idempotent: the signal handler, the listener-crash bridge (see Start), and
	// the boot-error cleanup can all reach here. Only the first proceeds; the rest
	// return immediately so close(a.done) runs exactly once.
	if !a.stopping.CompareAndSwap(false, true) {
		return
	}
	if a.teamOne.ID > 0 {
		ctx = tenant.With(ctx, a.teamOne)
	}

	// Drain in-flight gRPC/REST requests and stop the listener before tearing
	// anything down, so handlers don't race against stopped workers or a closed
	// connection pool.
	if a.hs != nil {
		shutdownCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
		if err := a.hs.Shutdown(shutdownCtx); err != nil {
			slog.Default().ErrorContext(ctx, "error draining http server on shutdown",
				slog.String("err", err.Error()),
			)
		}
		cancel()
	}

	// Pattern access service: flush pending access stats and stop its limiters/ticker
	// while the DB is still open (the flush writes rows).
	if a.patternSvc != nil {
		a.patternSvc.Stop()
	}
	// Same contract for the run pack service: its flush writes rows, so it stops before the
	// DB does.
	if a.runPackSvc != nil {
		a.runPackSvc.Stop()
	}
	// И для публичной ссылки на файл — по тому же договору: её сброс тоже пишет строки.
	if a.fileLinkSvc != nil {
		a.fileLinkSvc.Stop()
	}

	// The HTTP listener has drained, so no new admin RPC can spawn a revalidation.
	// Cancel and wait (bounded) for any in-flight ones so best-effort Vercel ISR
	// calls don't keep retrying after shutdown. It also drains detached waitlist
	// notifications, which DO touch the DB — so keep this before the DB close.
	if a.adminS != nil {
		revalStopCtx, revalStopCancel := context.WithTimeout(ctx, 10*time.Second)
		a.adminS.StopRevalidation(revalStopCtx)
		revalStopCancel()
	}

	// Terminate the in-memory rate-limiter cleanup goroutines (frontend + auth + admin).
	// They are effectively singletons living the whole process, but stopping them
	// keeps lifecycle discipline consistent with the other background components.
	if a.frontendS != nil {
		a.frontendS.StopRateLimiter()
	}
	if a.authS != nil {
		a.authS.StopRateLimiter()
	}
	if a.adminS != nil {
		a.adminS.StopRateLimiter()
	}

	// Stop workers before closing DB — avoids panics and error storms from workers
	// hitting a closed connection. In-flight emails remain in DB and will be retried on next run.
	if a.cdw != nil {
		_ = a.cdw.Stop()
	}
	if a.shopMail != nil {
		_ = a.shopMail.Stop()
	}
	if a.ma != nil {
		_ = a.ma.Stop()
	}
	if a.oc != nil {
		_ = a.oc.Stop()
	}
	if a.dsw != nil {
		_ = a.dsw.Stop()
	}
	if a.sc != nil {
		_ = a.sc.Stop()
	}
	// Inside the workers block, i.e. ABOVE a.db.Close() below: this worker's tick runs the
	// import-expiry UPDATE, and Stop does not return until that goroutine is gone.
	if a.acw != nil {
		_ = a.acw.Stop()
	}
	if a.taskOG != nil {
		a.taskOG.Stop()
	}
	if a.taw != nil {
		_ = a.taw.Stop()
	}
	if a.trw != nil {
		a.trw.Stop()
	}
	if a.tm != nil {
		_ = a.tm.Stop()
	}
	if a.maw != nil {
		_ = a.maw.Stop()
	}
	if a.om != nil {
		_ = a.om.Stop()
	}
	if a.ap != nil {
		_ = a.ap.Stop()
	}
	if a.fxw != nil {
		_ = a.fxw.Stop()
	}
	if a.sdw != nil {
		_ = a.sdw.Stop()
	}
	if a.aiRecon != nil {
		_ = a.aiRecon.Stop()
	}
	if a.aireg != nil {
		_ = a.aireg.Stop()
	}
	// Inside the workers block, i.e. ABOVE a.db.Close(): a pass that has already paid a provider
	// finishes writing the charge and the picture on a context that ignores cancellation, and Stop
	// waits for it. Moving this below the close would turn a redeploy landing mid-generation into
	// a purchase with no record of it.
	if a.dgw != nil {
		_ = a.dgw.Stop()
	}
	// По тому же доводу, что и выше: подметание, уже снявшее резерв, обязано дописать это в живой
	// пул, поэтому останов идёт ДО закрытия базы.
	if a.dgs != nil {
		_ = a.dgs.Stop()
	}
	if a.sr != nil {
		_ = a.sr.Stop()
	}
	if a.ga4w != nil {
		_ = a.ga4w.Stop()
	}

	// Stop the in-memory stock reservation manager's cleanup goroutine.
	if a.rm != nil {
		a.rm.Stop()
	}

	// Stop the in-process Stripe payment monitors AFTER the workers but BEFORE the
	// DB is closed: monitors derive from a processor-wide parent context and may be
	// mid-write (mark-paid / expire), so they must drain against a live connection
	// pool rather than race a closed one.
	monStopCtx, monStopCancel := context.WithTimeout(ctx, 15*time.Second)
	if a.stripeMain != nil {
		a.stripeMain.StopAllMonitors(monStopCtx)
	}
	if a.stripeTest != nil {
		a.stripeTest.StopAllMonitors(monStopCtx)
	}
	monStopCancel()
	a.stopShopPay(ctx)

	if a.bqc != nil {
		a.bqc.Close()
	}
	// Nil-guarded: Stop is also the boot-error cleanup path, where Start may have
	// failed before store.New assigned a.db.
	if a.stopDay30 != nil {
		a.stopDay30()
	}
	if a.stopStorage != nil {
		a.stopStorage()
	}
	if a.stopAIRollup != nil {
		a.stopAIRollup()
	}
	if a.stopProvisioner != nil {
		a.stopProvisioner()
	}
	if a.stopTeamsMail != nil {
		a.stopTeamsMail()
	}
	if a.stopTaskBoardHeal != nil {
		a.stopTaskBoardHeal()
	}
	if a.db != nil {
		a.db.Close()
	}
	if a.platform != nil {
		if err := a.platform.Close(); err != nil {
			slog.Default().WarnContext(ctx, "closing the control plane failed", slog.String("err", err.Error()))
		}
	}
	close(a.done)
}

// Done returns a channel that is closed after the application has exited
func (a *App) Done() chan struct{} {
	return a.done
}

// newStripeProcessor keeps Stripe's strict constructor as the default while
// allowing an explicitly disabled processor in isolated non-production
// environments. A disabled processor is represented by nil; API handler lookup
// checks that state and returns payment-unavailable instead of dereferencing it.
func newStripeProcessor(
	ctx context.Context,
	c *stripe.Config,
	rep dependency.Repository,
	mailer dependency.Mailer,
	method entity.PaymentMethodName,
) (dependency.Invoicer, error) {
	if c != nil && !c.Enabled {
		slog.Default().InfoContext(ctx, "stripe processor disabled",
			slog.String("payment_method", string(method)))
		return nil, nil
	}
	return stripe.New(ctx, c, rep, mailer, method)
}

// buildHealthRegistry collects the constructed workers (those that implement
// health.Reporter), the DB pool-stats provider, and the analytics circuit
// breakers into the registry consumed by GET /statusz. Workers that were not
// started (nil) are skipped. ga4Client is passed explicitly because it is a
// local in Start, not a field on App.
func (a *App) buildHealthRegistry(ga4Client *ga4.Client) *health.Registry {
	reg := &health.Registry{Problems: append([]string(nil), a.problems...)}

	// Workers. Each appended only if non-nil and actually implements Reporter.
	// a.ma is a dependency.Mailer interface; the concrete *mail.Mailer is a
	// Reporter, so it is type-asserted.
	addWorker := func(r health.Reporter) {
		if r != nil {
			reg.Workers = append(reg.Workers, r)
		}
	}
	if a.ma != nil {
		ma := a.ma
		if r, ok := ma.(*mail.ShopRouter); ok {
			ma = r.Storefront()
		}
		if r, ok := ma.(health.Reporter); ok {
			addWorker(r)
		}
	}
	if a.shopMail != nil {
		addWorker(a.shopMail)
	}
	if a.cdw != nil {
		addWorker(a.cdw)
	}
	if a.oc != nil {
		addWorker(a.oc)
	}
	if a.dsw != nil {
		addWorker(a.dsw)
	}
	if a.sc != nil {
		addWorker(a.sc)
	}
	if a.acw != nil {
		addWorker(a.acw)
	}
	if a.taw != nil {
		addWorker(a.taw)
	}
	if a.trw != nil {
		addWorker(a.trw)
	}
	if a.tm != nil {
		addWorker(a.tm)
	}
	if a.maw != nil {
		addWorker(a.maw)
	}
	if a.om != nil {
		addWorker(a.om)
	}
	if a.ap != nil {
		addWorker(a.ap)
	}
	if a.fxw != nil {
		addWorker(a.fxw)
	}
	if a.sdw != nil {
		addWorker(a.sdw)
	}
	if a.aiRecon != nil {
		addWorker(a.aiRecon)
	}
	if a.aireg != nil {
		addWorker(a.aireg)
	}
	if a.dgw != nil {
		addWorker(a.dgw)
	}
	if a.dgs != nil {
		addWorker(a.dgs)
	}
	if a.sr != nil {
		addWorker(a.sr)
	}
	if a.ga4w != nil {
		addWorker(a.ga4w)
	}
	if a.rm != nil {
		addWorker(a.rm)
	}

	// DB pool stats (only the MySQL store exposes them).
	if mysqlStore, ok := a.db.(*store.MYSQLStore); ok {
		reg.DB = mysqlStore
	}

	// Circuit breakers (cheap getters on the analytics clients).
	if ga4Client != nil {
		reg.Breakers = append(reg.Breakers, health.BreakerReporter{
			BreakerName: "ga4",
			StateFunc: func() circuitbreaker.State {
				return ga4Client.CircuitBreakerState()
			},
		})
	}
	if a.bqc != nil {
		bqc := a.bqc
		reg.Breakers = append(reg.Breakers, health.BreakerReporter{
			BreakerName: "bigquery",
			StateFunc: func() circuitbreaker.State {
				return bqc.CircuitBreakerState()
			},
		})
	}

	return reg
}

// stripeOrderExpirer routes an order's safety-net expiry to the correct Stripe
// processor (live vs test) by its payment method, running the provider-checked
// expiry that confirms a succeeded payment instead of cancelling it. For
// non-card methods (or when a processor is unavailable) it falls back to the
// store-level expiry, which only cancels orders whose payment is not done.
// Implements ordercleanup.PaymentExpirer.
type stripeOrderExpirer struct {
	repo dependency.Repository
	main ordercleanup.PaymentExpirer
	test ordercleanup.PaymentExpirer
}

func (e *stripeOrderExpirer) ExpireOrderPayment(ctx context.Context, orderUUID string) error {
	payment, err := e.repo.Order().GetPaymentByOrderUUID(ctx, orderUUID)
	if err != nil {
		return fmt.Errorf("can't get payment for order %s: %w", orderUUID, err)
	}

	pm, ok := cache.GetPaymentMethodById(ctx, payment.PaymentMethodID)
	if ok {
		switch pm.Method.Name {
		case entity.CARD:
			if e.main != nil {
				return e.main.ExpireOrderPayment(ctx, orderUUID)
			}
		case entity.CARD_TEST:
			if e.test != nil {
				return e.test.ExpireOrderPayment(ctx, orderUUID)
			}
		}
	}

	// Non-card method or processor unavailable: the store-level expiry only
	// cancels orders whose payment is not done, so it is safe as a fallback.
	_, err = e.repo.Order().ExpireOrderPayment(ctx, orderUUID)
	return err
}

// teamOneFromConfig is team #1 on TENANT_TEAM1_DB, which config resolved from MYSQL_DSN.
func (a *App) teamOneFromConfig() (tenant.Team, error) {
	db := a.c.Platform.Team1DB
	if db == "" {
		// Runs before store.New registers tls=custom, so not mysql.ParseDSN.
		var err error
		if db, err = store.DSNDatabase(a.c.DB.DSN); err != nil {
			return tenant.Team{}, fmt.Errorf("team #1 database: %w", err)
		}
	}
	if db == "" {
		return tenant.Team{}, errors.New("team #1 database: MYSQL_DSN names no database")
	}
	return tenant.TeamOne(db), nil
}

// startPlatform opens the control plane and adopts team #1 (teams mode on only). ctx carries team
// #1, so the admins list is read from team #1's database.
func (a *App) startPlatform(ctx context.Context) error {
	if !a.c.Platform.Enabled() {
		return nil
	}
	// OAUTH_*: a half-set provider refuses the boot before anything opens (the error names the
	// variable, never its value). Nothing set boots without provider sign-in.
	if _, err := oauthflow.BuildConfig(a.c.Platform); err != nil {
		return err
	}
	st, err := platformstore.Open(ctx, a.c.Platform.DSN)
	if err != nil {
		return err
	}
	accounts, err := a.db.Admin().ListAccounts(ctx)
	if err != nil {
		_ = st.Close()
		return fmt.Errorf("list team #1 admins: %w", err)
	}
	admins := make([]platformstore.TeamOneAdmin, 0, len(accounts))
	for _, acc := range accounts {
		admins = append(admins, platformstore.TeamOneAdmin{
			Username:     acc.Username,
			PasswordHash: acc.PasswordHash,
			Super:        acc.IsSuper,
			Disabled:     acc.Disabled,
			JoinPending:  acc.JoinPending,
		})
	}
	// TENANT_TEAM1_PROFILE: applied on every boot; operator overrides (updated_by set) survive.
	if err := st.EnsureTeamOneProfile(ctx, a.teamOne.DBName, admins, a.c.Platform.Team1Profile); err != nil {
		_ = st.Close()
		return err
	}
	// PLATFORM_OPERATOR_SECOND_STEP (before serving, so the edge has cached no session yet): turning
	// it on ends every operator session and hand-off code issued without the authenticator-app step.
	revoked, turnedOn, err := st.ApplyOperatorSecondStepSwitch(ctx, a.c.Platform.SecondStepOn(),
		time.Now().UTC().Truncate(time.Millisecond))
	if err != nil {
		_ = st.Close()
		return fmt.Errorf("operator second step switch: %w", err)
	}
	if turnedOn {
		slog.Default().WarnContext(ctx, "teams: operator second step turned on; operators signed out",
			slog.Int("sessions", len(revoked)))
	}
	a.platform = st
	return nil
}

// startTeamsWorkers starts the teams-mode workers (teams mode on only).
func (a *App) startTeamsWorkers(ctx context.Context) error {
	if a.platform == nil {
		return nil
	}
	stop, err := a.startTeamsMail(ctx) // B3 HOOK: platform mail is wired inside app/teams_mail.go
	if err != nil {
		return fmt.Errorf("teams mail: %w", err)
	}
	a.stopTeamsMail = stop
	if stop, err = a.startProvisioner(ctx); err != nil { // B4 HOOK: provisioning worker is wired inside app/teams_provision.go
		return fmt.Errorf("provisioner: %w", err)
	}
	a.stopProvisioner = stop
	if stop, err = a.startAIRollup(ctx); err != nil { // A1: per-team AI spend → control plane (teams_ai.go)
		return fmt.Errorf("ai spend rollup: %w", err)
	}
	a.stopAIRollup = stop
	a.stopStorage = a.startStorageMeter(ctx)              // X11: storage cap + daily recount (teams_storage.go)
	if a.stopDay30, err = a.startDay30(ctx); err != nil { // D3: day-30 purge and wipe (teams_day30.go)
		return fmt.Errorf("day-30 loop: %w", err)
	}
	return nil
}

// bucketOpenURL is the host-checked url reader of the AI transports (bucket.Bucket.OpenManagedURL:
// our own host by key, a read-only host of team #1 over https). nil when the file store is not a
// *bucket.Bucket — the transports then keep KeyFromURL + Objects.
func (a *App) bucketOpenURL() func(ctx context.Context, rawURL string) (io.ReadCloser, int64, error) {
	if bk, ok := a.b.(*bucket.Bucket); ok {
		return bk.OpenManagedURL
	}
	return nil
}

// noteProblem records a boot fault that leaves a feature off without stopping the server: an ERROR
// log now and a line in GET /statusz "problems".
func (a *App) noteProblem(ctx context.Context, msg string) {
	slog.Default().ErrorContext(ctx, msg)
	a.problems = append(a.problems, msg)
}
