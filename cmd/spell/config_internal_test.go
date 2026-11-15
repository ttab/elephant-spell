package main

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/urfave/cli/v3"
)

// parseRun parses args with the run command's real flag set and hands the
// parsed command to inspect instead of starting the service.
func parseRun(t *testing.T, inspect func(c *cli.Command), args ...string) {
	t.Helper()

	cmd := newRunCommand(func(_ context.Context, c *cli.Command) error {
		inspect(c)

		return nil
	})

	err := cmd.Run(t.Context(), append([]string{"run"}, args...))
	if err != nil {
		t.Fatalf("parse %v: %v", args, err)
	}
}

// clearConfigEnv unsets every variable the tests below read, so that a
// developer's shell cannot leak into them.
func clearConfigEnv(t *testing.T) {
	t.Helper()

	for _, name := range []string{
		"UI_OIDC_PROVIDER", "UI_OIDC_ISSUER", "UI_CLIENT_ID",
		"UI_CLIENT_SECRET", "UI_CALLBACK_URL",
		"REPOSITORY_ENDPOINT", "NO_ENTITY_SYNC",
		"CLIENT_ID", "CLIENT_SECRET",
		"OIDC_PROVIDER", "OIDC_ISSUER", "CALLBACK_URL",
	} {
		// Setenv registers the restore; the variable is then
		// removed, since an empty value still counts as set.
		t.Setenv(name, "")

		err := os.Unsetenv(name)
		if err != nil {
			t.Fatalf("unset %s: %v", name, err)
		}
	}
}

func TestClientsAreSeparate(t *testing.T) {
	clearConfigEnv(t)

	t.Setenv("CLIENT_ID", "spell")
	t.Setenv("CLIENT_SECRET", "service-secret")
	t.Setenv("UI_CLIENT_ID", "spell-ui")
	t.Setenv("UI_CLIENT_SECRET", "ui-secret")
	t.Setenv("UI_OIDC_PROVIDER", "https://login.example.com/realms/elephant")

	var (
		ui                    uiConfig
		uiErr                 error
		serviceID, serviceSec string
	)

	parseRun(t, func(c *cli.Command) {
		ui, uiErr = uiConfigFromCLI(c)
		serviceID = c.String("client-id")
		serviceSec = c.String("client-secret")
	})

	if uiErr != nil {
		t.Fatalf("UI config: %v", uiErr)
	}

	if !ui.Enabled {
		t.Fatal("the UI is off with UI_OIDC_PROVIDER set")
	}

	if ui.ClientID != "spell-ui" || ui.ClientSecret != "ui-secret" {
		t.Errorf("UI client = %q/%q, want spell-ui/ui-secret",
			ui.ClientID, ui.ClientSecret)
	}

	if serviceID != "spell" || serviceSec != "service-secret" {
		t.Errorf("service account = %q/%q, want spell/service-secret",
			serviceID, serviceSec)
	}

	if ui.CallbackURL != DefaultUICallbackURL {
		t.Errorf("callback URL = %q, want the default %q",
			ui.CallbackURL, DefaultUICallbackURL)
	}
}

func TestUIConfig(t *testing.T) {
	cases := []struct {
		name        string
		args        []string
		wantEnabled bool
		wantErr     []string
	}{
		{
			name: "off without a provider",
			args: []string{"--ui-client-id", "spell-ui"},
		},
		{
			name: "on with a provider and a client",
			args: []string{
				"--ui-oidc-provider", "https://login.example.com",
				"--ui-client-id", "spell-ui",
				"--ui-client-secret", "s",
			},
			wantEnabled: true,
		},
		{
			name: "client missing",
			args: []string{
				"--ui-oidc-provider", "https://login.example.com",
			},
			wantErr: []string{"UI_CLIENT_ID", "UI_CLIENT_SECRET"},
		},
		{
			name: "callback cleared",
			args: []string{
				"--ui-oidc-provider", "https://login.example.com",
				"--ui-client-id", "spell-ui",
				"--ui-client-secret", "s",
				"--ui-callback-url", "",
			},
			wantErr: []string{"UI_CALLBACK_URL"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearConfigEnv(t)

			var (
				ui  uiConfig
				err error
			)

			parseRun(t, func(c *cli.Command) {
				ui, err = uiConfigFromCLI(c)
			}, tc.args...)

			if len(tc.wantErr) > 0 {
				if err == nil {
					t.Fatal("no error")
				}

				for _, want := range tc.wantErr {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error %q does not name %s", err, want)
					}
				}

				return
			}

			if err != nil {
				t.Fatalf("UI config: %v", err)
			}

			if ui.Enabled != tc.wantEnabled {
				t.Errorf("enabled = %v, want %v", ui.Enabled, tc.wantEnabled)
			}
		})
	}
}

func TestEntitySyncConfig(t *testing.T) {
	const endpoint = "https://repository.api.stage.tt.ecms.se"

	service := []string{"--client-id", "spell", "--client-secret", "s"}

	cases := []struct {
		name        string
		args        []string
		wantEnabled bool
		wantReason  string
		wantErr     []string
	}{
		{
			name:       "off without an endpoint",
			args:       service,
			wantReason: entitySyncOffNoEndpoint,
		},
		{
			name:       "off without an endpoint needs no service account",
			wantReason: entitySyncOffNoEndpoint,
		},
		{
			name: "on with an endpoint and a service account",
			args: append([]string{
				"--repository-endpoint", endpoint,
			}, service...),
			wantEnabled: true,
		},
		{
			name: "switched off",
			args: []string{
				"--repository-endpoint", endpoint, "--no-entity-sync",
			},
			wantReason: entitySyncOffDisabled,
		},
		{
			name:    "on without a service account",
			args:    []string{"--repository-endpoint", endpoint},
			wantErr: []string{"CLIENT_ID", "CLIENT_SECRET"},
		},
		{
			name: "endpoint without a scheme",
			args: append([]string{
				"--repository-endpoint", "repository.api.stage.tt.ecms.se",
			}, service...),
			wantErr: []string{"REPOSITORY_ENDPOINT"},
		},
		{
			name: "endpoint without a host",
			args: append([]string{
				"--repository-endpoint", "https://",
				"--no-entity-sync",
			}, service...),
			wantErr: []string{"REPOSITORY_ENDPOINT"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearConfigEnv(t)

			var (
				conf entitySyncConfig
				err  error
			)

			parseRun(t, func(c *cli.Command) {
				conf, err = entitySyncConfigFromCLI(c)
			}, tc.args...)

			if len(tc.wantErr) > 0 {
				if err == nil {
					t.Fatal("no error")
				}

				for _, want := range tc.wantErr {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error %q does not name %s", err, want)
					}
				}

				return
			}

			if err != nil {
				t.Fatalf("entity sync config: %v", err)
			}

			if conf.Enabled != tc.wantEnabled {
				t.Errorf("enabled = %v, want %v",
					conf.Enabled, tc.wantEnabled)
			}

			if conf.OffReason != tc.wantReason {
				t.Errorf("reason = %q, want %q",
					conf.OffReason, tc.wantReason)
			}

			// The service account's token is requested with the
			// sync's read scopes only while the sync is on.
			var wantScopes []string

			if tc.wantEnabled {
				wantScopes = []string{"eventlog_read", "doc_read"}
			}

			if got := conf.Scopes(); !slices.Equal(got, wantScopes) {
				t.Errorf("scopes = %q, want %q", got, wantScopes)
			}
		})
	}
}

func TestEntitySyncFromEnv(t *testing.T) {
	clearConfigEnv(t)

	t.Setenv("REPOSITORY_ENDPOINT", "https://repository.example.com")
	t.Setenv("NO_ENTITY_SYNC", "true")

	var (
		conf entitySyncConfig
		err  error
	)

	parseRun(t, func(c *cli.Command) {
		conf, err = entitySyncConfigFromCLI(c)
	})

	if err != nil {
		t.Fatalf("entity sync config: %v", err)
	}

	if conf.Enabled || conf.OffReason != entitySyncOffDisabled {
		t.Errorf("got enabled=%v reason=%q, want off by NO_ENTITY_SYNC",
			conf.Enabled, conf.OffReason)
	}

	if conf.RepositoryEndpoint != "https://repository.example.com" {
		t.Errorf("endpoint = %q", conf.RepositoryEndpoint)
	}
}

func TestStaleUIEnv(t *testing.T) {
	env := map[string]string{
		"OIDC_PROVIDER": "https://login.example.com",
		"CALLBACK_URL":  "",
		"CLIENT_ID":     "spell",
	}

	got := staleUIEnv(func(name string) (string, bool) {
		v, ok := env[name]

		return v, ok
	})

	want := []string{"OIDC_PROVIDER", "CALLBACK_URL"}

	if !slices.Equal(got, want) {
		t.Errorf("stale = %v, want %v", got, want)
	}
}
