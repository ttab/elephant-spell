package main

import (
	"errors"
	"fmt"
	"net/url"

	"github.com/ttab/elephant-spell/internal"
	"github.com/urfave/cli/v3"
)

// DefaultUICallbackURL is the redirect URI the web UI's login returns to when
// --ui-callback-url is not set, matching the default --addr.
const DefaultUICallbackURL = "http://localhost:1080/auth/callback"

// uiFlags are the web UI's browser login client. They are separate from the
// service account's --client-id and --client-secret, which are elephantine's
// flags: the browser client is used for the authorization code flow and
// nothing else.
func uiFlags() []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{
			Name:    "ui-oidc-provider",
			Sources: cli.EnvVars("UI_OIDC_PROVIDER"),
			Usage: "OIDC provider URL for the dictionary management UI." +
				" Unset, the UI is not served and the other --ui-* flags" +
				" do not apply",
		},
		&cli.StringFlag{
			Name:    "ui-oidc-issuer",
			Sources: cli.EnvVars("UI_OIDC_ISSUER"),
			Usage:   "OIDC issuer URL (optional, for validating tokens from a different issuer)",
		},
		&cli.StringFlag{
			Name:    "ui-client-id",
			Sources: cli.EnvVars("UI_CLIENT_ID"),
			Usage:   "The UI's browser login client, required with --ui-oidc-provider",
		},
		&cli.StringFlag{
			Name:    "ui-client-secret",
			Sources: cli.EnvVars("UI_CLIENT_SECRET"),
			Usage:   "Secret of the UI's browser login client, required with --ui-oidc-provider",
		},
		&cli.StringFlag{
			Name:    "ui-callback-url",
			Sources: cli.EnvVars("UI_CALLBACK_URL"),
			Value:   DefaultUICallbackURL,
			Usage:   "Redirect URI registered for the UI client",
		},
	}
}

// entitySyncFlags configure the entity sync from the repository. Its
// credentials are the service account's --client-id and --client-secret.
func entitySyncFlags() []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{
			Name:    "repository-endpoint",
			Sources: cli.EnvVars("REPOSITORY_ENDPOINT"),
			Usage: "Repository endpoint the entity sync reads from;" +
				" the entity sync is off when unset",
		},
		&cli.BoolFlag{
			Name:    "no-entity-sync",
			Sources: cli.EnvVars("NO_ENTITY_SYNC"),
			Usage:   "Leave the entity sync off; everything else serves",
		},
	}
}

// uiConfig is the web UI's browser login client.
type uiConfig struct {
	// Enabled is false when --ui-oidc-provider is unset, and then the
	// web UI is not served and nothing else here applies.
	Enabled bool

	ProviderURL  string
	Issuer       string
	ClientID     string
	ClientSecret string
	CallbackURL  string
}

// uiConfigFromCLI reads the --ui-* flags. The UI is off when
// --ui-oidc-provider is unset, and the result is an error naming the flag and
// its environment variable when the UI is on but a required setting is
// missing.
func uiConfigFromCLI(c *cli.Command) (uiConfig, error) {
	conf := uiConfig{
		ProviderURL:  c.String("ui-oidc-provider"),
		Issuer:       c.String("ui-oidc-issuer"),
		ClientID:     c.String("ui-client-id"),
		ClientSecret: c.String("ui-client-secret"),
		CallbackURL:  c.String("ui-callback-url"),
	}

	if conf.ProviderURL == "" {
		return uiConfig{}, nil
	}

	var errs []error

	required := []struct {
		flag, env, value string
	}{
		{"ui-client-id", "UI_CLIENT_ID", conf.ClientID},
		{"ui-client-secret", "UI_CLIENT_SECRET", conf.ClientSecret},
		{"ui-callback-url", "UI_CALLBACK_URL", conf.CallbackURL},
	}

	for _, r := range required {
		if r.value != "" {
			continue
		}

		errs = append(errs, fmt.Errorf(
			"--%s (%s) is required when --ui-oidc-provider is set",
			r.flag, r.env))
	}

	err := errors.Join(errs...)
	if err != nil {
		return uiConfig{}, err
	}

	conf.Enabled = true

	return conf, nil
}

// staleUIVariables are the environment variables the web UI was configured
// with before its client moved to UI_*. CLIENT_ID and CLIENT_SECRET are not
// among them: they are still read, as the service account.
var staleUIVariables = []string{"OIDC_PROVIDER", "OIDC_ISSUER", "CALLBACK_URL"}

// staleUIEnv returns the pre-UI_* variables that are set in the environment.
// Nothing reads them any more, so a deployment that still sets them has missed
// the rename, and its UI is off or not configured the way it thinks.
func staleUIEnv(lookup func(string) (string, bool)) []string {
	var stale []string

	for _, name := range staleUIVariables {
		_, ok := lookup(name)
		if !ok {
			continue
		}

		stale = append(stale, name)
	}

	return stale
}

// Reasons the entity sync is off, logged at startup.
const (
	entitySyncOffNoEndpoint = "--repository-endpoint (REPOSITORY_ENDPOINT) is unset"
	entitySyncOffDisabled   = "--no-entity-sync (NO_ENTITY_SYNC) is set"
)

// entitySyncConfig says whether the entity sync runs, and against which
// repository.
type entitySyncConfig struct {
	RepositoryEndpoint string
	Enabled            bool
	// OffReason says why Enabled is false.
	OffReason string
}

// entitySyncConfigFromCLI reads and validates the entity sync flags. The sync
// is on when a repository endpoint is set and --no-entity-sync is not. An
// endpoint that is set must be an absolute http or https URL, and a sync that
// is on needs the service account's --client-id and --client-secret.
func entitySyncConfigFromCLI(c *cli.Command) (entitySyncConfig, error) {
	conf := entitySyncConfig{
		RepositoryEndpoint: c.String("repository-endpoint"),
	}

	if conf.RepositoryEndpoint != "" {
		err := validateEndpoint(conf.RepositoryEndpoint)
		if err != nil {
			return entitySyncConfig{}, fmt.Errorf(
				"--repository-endpoint (REPOSITORY_ENDPOINT): %w", err)
		}
	}

	switch {
	case conf.RepositoryEndpoint == "":
		conf.OffReason = entitySyncOffNoEndpoint

		return conf, nil
	case c.Bool("no-entity-sync"):
		conf.OffReason = entitySyncOffDisabled

		return conf, nil
	}

	var errs []error

	if c.String("client-id") == "" {
		errs = append(errs, errors.New(
			"--client-id (CLIENT_ID), the service account, is required"+
				" when the entity sync is on"))
	}

	if c.String("client-secret") == "" {
		errs = append(errs, errors.New(
			"--client-secret (CLIENT_SECRET), the service account's secret,"+
				" is required when the entity sync is on"))
	}

	err := errors.Join(errs...)
	if err != nil {
		return entitySyncConfig{}, err
	}

	conf.Enabled = true

	return conf, nil
}

// Scopes are the scopes the service account's token is requested with: the
// entity sync's when it is on, and none when it is off, so that no token is
// ever fetched for a sync that does not run.
func (c entitySyncConfig) Scopes() []string {
	if !c.Enabled {
		return nil
	}

	return internal.EntitySyncScopes()
}

func validateEndpoint(endpoint string) error {
	u, err := url.Parse(endpoint)
	if err != nil {
		return fmt.Errorf("parse URL: %w", err)
	}

	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("%q is not an http or https URL", endpoint)
	}

	if u.Host == "" {
		return fmt.Errorf("%q has no host", endpoint)
	}

	return nil
}
