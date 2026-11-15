package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"runtime/debug"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/joho/godotenv"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/ttab/elephant-api/repository"
	spell "github.com/ttab/elephant-spell"
	"github.com/ttab/elephant-spell/docs"
	"github.com/ttab/elephant-spell/hunspell"
	"github.com/ttab/elephant-spell/internal"
	"github.com/ttab/elephantine"
	"github.com/ttab/elephantine/pg"
	"github.com/ttab/howdah"
	"github.com/urfave/cli/v3"
	"golang.org/x/oauth2"
)

// DefaultDBMaxConns is the size of the pool queries run on, set here rather
// than left to pgx: its default is max(4, NumCPU()) read from the node's cpuset
// rather than the cgroup quota, so an unset pool tracks whichever node the pod
// lands on and changes size invisibly on reschedule.
//
// Spellchecking never touches the database — Text and Suggestions answer from
// the in-memory checkers — so the pool only carries the dictionary and rule
// management RPCs and the background work. The background work is the entry
// updater draining the local eventlog (one query at a time), the eventlog
// pruner and its job lock, the entity sync and its job lock on the replica
// that holds it, and, when no bouncer is configured, the subscriber's ping.
// That is at most six connections, though the job locks only hold one for a
// ping every ten seconds. The management writes are editor-driven and
// serialise on the local eventlog's exclusive lock, which the entity sync also
// takes once per batch, so extra concurrent writers queue on the lock while
// each holding a connection; eight leaves room for a few of them on top of
// the background work. Trim or grow it once
// pgxpool_empty_acquire_wait_seconds_total says what it actually needs.
const DefaultDBMaxConns = 8

func main() {
	err := godotenv.Load()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		slog.Error("exiting: ",
			elephantine.LogKeyError, err)
		os.Exit(1)
	}

	runCmd := newRunCommand(runSpell)

	app := cli.Command{
		Name:  "spell",
		Usage: "The Elephant spelling service",
		Commands: []*cli.Command{
			runCmd,
		},
	}

	if err := app.Run(context.Background(), os.Args); err != nil {
		slog.Error("failed to run application",
			elephantine.LogKeyError, err)
		os.Exit(1)
	}
}

// newRunCommand builds the run command with every flag it reads, so that
// tests parse the same flag set the service does.
func newRunCommand(action cli.ActionFunc) *cli.Command {
	runCmd := cli.Command{
		Name:        "run",
		Description: "Runs the spelling server",
		Action:      action,
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:    "addr",
				Sources: cli.EnvVars("ADDR"),
				Value:   ":1080",
			},
			&cli.StringFlag{
				Name:    "profile-addr",
				Sources: cli.EnvVars("PROFILE_ADDR"),
				Value:   ":1081",
			},
			&cli.StringFlag{
				Name:    "tls-addr",
				Value:   ":1443",
				Sources: cli.EnvVars("TLS_ADDR", "TLS_LISTEN_ADDR"),
			},
			&cli.StringFlag{
				Name:    "cert-file",
				Sources: cli.EnvVars("TLS_CERT_PATH"),
			},
			&cli.StringFlag{
				Name:    "key-file",
				Sources: cli.EnvVars("TLS_KEY_PATH"),
			},
			&cli.StringFlag{
				Name:    "log-level",
				Sources: cli.EnvVars("LOG_LEVEL"),
				Value:   "debug",
			},
			&cli.StringFlag{
				Name:    "parameter-source",
				Sources: cli.EnvVars("PARAMETER_SOURCE"),
				Value:   "ssm",
			},
			// G101: the default is the local development database
			// created by "mage sql:db", which is the only place
			// this password reaches.
			//nolint:gosec
			&cli.StringFlag{
				Name:    "db",
				Value:   "postgres://elephant-spell:pass@localhost/elephant-spell",
				Sources: cli.EnvVars("CONN_STRING"),
			},
			&cli.StringFlag{
				Name:    "db-parameter",
				Sources: cli.EnvVars("CONN_STRING_PARAMETER"),
			},
			&cli.StringFlag{
				Name:    "db-bouncer",
				Sources: cli.EnvVars("BOUNCER_CONN_STRING"),
			},
			&cli.IntFlag{
				Name:    "db-max-conns",
				Sources: cli.EnvVars("DB_MAX_CONNS"),
				Value:   DefaultDBMaxConns,
				Usage: "Maximum size of the Postgres connection pool used for" +
					" queries. Overrides pool_max_conns in the connection string." +
					" Zero or less leaves the pool to size itself, which means" +
					" max(4, NumCPU()) read from the node's cpuset. With a bouncer" +
					" configured the direct pool is fixed at 2 and this applies" +
					" to the bouncer pool.",
			},
			&cli.IntFlag{
				Name:    "hunspell-handles",
				Sources: cli.EnvVars("HUNSPELL_HANDLES"),
				Value:   hunspell.DefaultHandles,
				Usage: "Maximum number of hunspell handles per language, and" +
					" so how many checks run hunspell for one language at" +
					" once. Each language loads one at startup and another" +
					" whenever a check finds every handle busy.",
			},
			&cli.IntFlag{
				Name:    "max-expansions",
				Sources: cli.EnvVars("MAX_EXPANSIONS"),
				Value:   internal.DefaultMaxExpansions,
				Usage: "Maximum number of strings an entry's common mistakes" +
					" may expand to, all of its {a|b} patterns together." +
					" Larger entries are refused on write and skipped on load.",
			},
			&cli.StringSliceFlag{
				Name:    "cors-host",
				Usage:   "CORS hosts to allow, supports wildcards",
				Sources: cli.EnvVars("CORS_HOSTS"),
			},
			&cli.DurationFlag{
				Name:    "ping-interval",
				Usage:   "How often to send listener ping notifications",
				Sources: cli.EnvVars("PING_INTERVAL"),
				Value:   5 * time.Minute,
			},
			&cli.DurationFlag{
				Name:    "ping-grace",
				Usage:   "How long to wait for a ping before reconnecting the listener",
				Sources: cli.EnvVars("PING_GRACE"),
				Value:   7 * time.Minute,
			},
			&cli.StringFlag{
				Name:    "default-language",
				Sources: cli.EnvVars("DEFAULT_LANGUAGE"),
				Usage:   "Language to redirect to from the root page",
				Value:   "sv-se",
			},
			&cli.BoolFlag{
				Name:    "insecure-cookies",
				Sources: cli.EnvVars("INSECURE_COOKIES"),
				Usage: "Drop the Secure attribute from session cookies," +
					" needed when serving the UI over plain HTTP locally",
			},
		},
	}

	runCmd.Flags = append(runCmd.Flags, uiFlags()...)
	runCmd.Flags = append(runCmd.Flags, entitySyncFlags()...)

	// elephantine's flags include --client-id and --client-secret
	// (CLIENT_ID, CLIENT_SECRET): the service account. Spell declares no
	// flags of those names of its own; the UI's client is --ui-client-*.
	runCmd.Flags = append(runCmd.Flags, elephantine.AuthenticationCLIFlags()...)

	return &runCmd
}

func runSpell(ctx context.Context, c *cli.Command) error {
	var (
		addr              = c.String("addr")
		profileAddr       = c.String("profile-addr")
		tlsAddr           = c.String("tls-addr")
		certFile          = c.String("cert-file")
		keyFile           = c.String("key-file")
		logLevel          = c.String("log-level")
		corsHosts         = c.StringSlice("cors-host")
		connString        = c.String("db")
		bouncerConnString = c.String("db-bouncer")
		dbMaxConns        = c.Int("db-max-conns")
		hunspellHandles   = c.Int("hunspell-handles")
		maxExpansions     = c.Int("max-expansions")
		pingInterval      = c.Duration("ping-interval")
		pingGrace         = c.Duration("ping-grace")
		defaultLanguage   = c.String("default-language")
	)

	logger := elephantine.SetUpLogger(logLevel, os.Stdout)

	ui, err := uiConfigFromCLI(c)
	if err != nil {
		return fmt.Errorf("configure the web UI: %w", err)
	}

	entitySync, err := entitySyncConfigFromCLI(c)
	if err != nil {
		return fmt.Errorf("configure the entity sync: %w", err)
	}

	stale := staleUIEnv(os.LookupEnv)
	if len(stale) > 0 {
		logger.WarnContext(ctx,
			"ignoring web UI variables from before the UI_* rename",
			"variables", stale,
			"see", "UI_OIDC_PROVIDER, UI_OIDC_ISSUER, UI_CALLBACK_URL")
	}

	if !ui.Enabled {
		logger.InfoContext(ctx, "the web UI is off",
			"reason", "--ui-oidc-provider (UI_OIDC_PROVIDER) is unset")
	}

	if entitySync.Enabled {
		logger.InfoContext(ctx, "the entity sync is on",
			"repository_endpoint", entitySync.RepositoryEndpoint)
	} else {
		logger.InfoContext(ctx, "the entity sync is off",
			"reason", entitySync.OffReason)
	}

	if hunspellHandles < 1 {
		return fmt.Errorf("--hunspell-handles must be at least 1, got %d",
			hunspellHandles)
	}

	if maxExpansions < 1 {
		return fmt.Errorf("--max-expansions must be at least 1, got %d",
			maxExpansions)
	}

	defer func() {
		if p := recover(); p != nil {
			slog.ErrorContext(ctx, "panic during setup",
				elephantine.LogKeyError, p,
				"stack", string(debug.Stack()),
			)

			os.Exit(2)
		}
	}()

	// LISTEN cannot go through PgBouncer in transaction pooling mode, so the
	// subscriber always runs on a direct pool. WithPubSub gives it one of
	// its own, sized pg.DefaultPubSubMaxConns, when a bouncer is configured
	// and everything else goes through the bouncer; without one the direct
	// pool is the only pool.
	pools, err := pg.NewPools(ctx,
		prometheus.DefaultRegisterer, connString, dbMaxConns,
		pg.WithBouncer(bouncerConnString),
		pg.WithPubSub(),
	)
	if err != nil {
		return fmt.Errorf("create database pools: %w", err)
	}

	defer func() {
		// Don't block for close
		go pools.Close()
	}()

	logger.InfoContext(ctx, "created connection pools",
		"max_conns", dbMaxConns,
		"separate_pubsub_pool", pools.PubSub != pools.Main)

	// CLIENT_ID and CLIENT_SECRET are the service account. Its token is
	// only requested, with the entity sync's scopes, when the sync is on;
	// the token source is lazy, so an unreachable token endpoint fails the
	// sync rather than the startup.
	auth, err := elephantine.AuthenticationConfigFromCLI(
		ctx, c, entitySync.Scopes())
	if err != nil {
		return fmt.Errorf("set up authentication: %w", err)
	}

	params := internal.Parameters{
		Addr:            addr,
		ProfileAddr:     profileAddr,
		TLSAddr:         tlsAddr,
		CertFile:        certFile,
		KeyFile:         keyFile,
		Logger:          logger,
		Database:        pools.Main,
		PubsubDatabase:  pools.PubSub,
		AuthInfoParser:  auth.AuthParser,
		Registerer:      prometheus.DefaultRegisterer,
		CORSHosts:       corsHosts,
		PingInterval:    pingInterval,
		PingGrace:       pingGrace,
		DefaultLanguage: defaultLanguage,
		HunspellHandles: hunspellHandles,
		MaxExpansions:   maxExpansions,
		InsecureCookies: c.Bool("insecure-cookies"),
	}

	if entitySync.Enabled {
		docs, err := repositoryClient(
			auth.TokenSource, entitySync.RepositoryEndpoint)
		if err != nil {
			return err
		}

		params.Documents = docs
	}

	if ui.Enabled {
		err := configureUI(ctx, logger, ui, &params)
		if err != nil {
			return err
		}
	}

	params.Templates = mustSubFS(spell.TemplateFS, "templates")
	params.Locales = mustSubFS(spell.LocaleFS, "locales")
	params.Assets = mustSubFS(spell.AssetFS, "assets")
	params.Docs = docs.FS

	app, err := internal.NewApplication(ctx, params)
	if err != nil {
		return fmt.Errorf("create application: %w", err)
	}

	err = app.Run(ctx)
	if err != nil {
		return fmt.Errorf("run application: %w", err)
	}

	return nil
}

// repositoryTimeout bounds one call to the repository. The longest the
// entity sync makes is a repository eventlog poll that waits ten seconds for
// new events.
const repositoryTimeout = 30 * time.Second

// clientRepository names the repository client in the client_* metrics.
const clientRepository = "repository"

// repositoryClient builds the entity sync's repository client, which
// authenticates as the service account and is instrumented as
// clientRepository.
func repositoryClient(
	ts oauth2.TokenSource, endpoint string,
) (repository.Documents, error) {
	instrumentation, err := elephantine.NewHTTPClientInstrumentation(
		prometheus.DefaultRegisterer)
	if err != nil {
		return nil, fmt.Errorf("set up HTTP client metrics: %w", err)
	}

	client := oauth2.NewClient(context.Background(), ts)
	client.Timeout = repositoryTimeout

	err = instrumentation.Client(clientRepository, client)
	if err != nil {
		return nil, fmt.Errorf("instrument the repository client: %w", err)
	}

	return repository.NewDocumentsProtobufClient(endpoint, client), nil
}

func mustSubFS(f fs.FS, directory string) fs.FS {
	s, err := fs.Sub(f, directory)
	if err != nil {
		panic(fmt.Errorf("create %q sub FS from embedded fs: %w",
			directory, err))
	}

	return s
}

// configureUI sets up the web UI's login client and cookie keyring. It runs
// only when the UI is on, so an RPC-only deployment needs neither an OIDC
// client of its own nor a cookie key.
func configureUI(
	ctx context.Context, logger *slog.Logger, ui uiConfig,
	params *internal.Parameters,
) error {
	// The keyring seals the session and post-login redirect cookies, and
	// is read from COOKIE_KEY_* — howdah.DefaultCookieKeyPrefix — so that
	// one secret naming convention holds across the fleet.
	keyring, err := howdah.CookieKeyringFromEnv(
		howdah.WithCookieKeyLogger(logger))
	if err != nil {
		return fmt.Errorf("read cookie keyring: %w", err)
	}

	params.CookieKeyring = keyring

	provider, err := oidc.NewProvider(ctx, ui.ProviderURL)
	if err != nil {
		return fmt.Errorf("create OIDC provider: %w", err)
	}

	verifierConfig := &oidc.Config{ClientID: ui.ClientID}

	if ui.Issuer != "" {
		verifierConfig.SkipIssuerCheck = true
	}

	verifier := provider.Verifier(verifierConfig)

	params.OIDCProvider = provider
	params.OIDCVerifier = verifier
	params.OIDCConfig = &oauth2.Config{
		ClientID:     ui.ClientID,
		ClientSecret: ui.ClientSecret,
		Endpoint:     provider.Endpoint(),
		RedirectURL:  ui.CallbackURL,
		Scopes: []string{
			oidc.ScopeOpenID, "profile", "email",
			internal.ScopeSpellcheckWrite,
		},
	}

	return nil
}
