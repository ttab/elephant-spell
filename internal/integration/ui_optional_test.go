package integration_test

import (
	"net/http"
	"testing"

	spellapi "github.com/ttab/elephant-api/spell"
	"github.com/ttab/elephant-spell/internal/integration"
)

// TestOptionalUI starts the server with and without the web UI. Without it
// the RPC surface still serves and the UI routes are not mounted at all.
func TestOptionalUI(t *testing.T) {
	cases := []struct {
		name       string
		opts       []integration.StackOption
		wantUIPage bool
	}{
		{name: "with_ui", wantUIPage: true},
		{name: "without_ui", opts: []integration.StackOption{
			integration.WithoutUI(),
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stack := integration.NewStack(t, tc.opts...)

			_, err := stack.Check.Text(t.Context(), &spellapi.TextRequest{
				Language: "sv-se",
				Text:     []string{"hej"},
			})
			if err != nil {
				t.Fatalf("check text: %v", err)
			}

			client := &http.Client{
				CheckRedirect: func(*http.Request, []*http.Request) error {
					return http.ErrUseLastResponse
				},
			}

			// The entity sync page is mounted with the rest of the
			// UI, whether or not the entity sync runs.
			for _, path := range []string{"/dictionaries/sv-se/", "/entities/"} {
				req, err := http.NewRequestWithContext(t.Context(),
					http.MethodGet, stack.BaseURL+path, nil)
				if err != nil {
					t.Fatalf("create request: %v", err)
				}

				res, err := client.Do(req)
				if err != nil {
					t.Fatalf("get UI page %s: %v", path, err)
				}

				err = res.Body.Close()
				if err != nil {
					t.Fatalf("close UI page %s: %v", path, err)
				}

				mounted := res.StatusCode != http.StatusNotFound

				if mounted != tc.wantUIPage {
					t.Errorf("UI page %s answered %d, want mounted=%v",
						path, res.StatusCode, tc.wantUIPage)
				}
			}
		})
	}
}
