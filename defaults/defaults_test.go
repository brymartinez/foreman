// Package defaults holds the configuration that make config installs.
package defaults

import (
	"path/filepath"
	"testing"

	"github.com/brymartinez/foreman/internal/config"
)

func TestShippingConfigLoadsWithoutPersonalSettings(t *testing.T) {
	path, err := filepath.Abs("config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("FOREMAN_CONFIG", path)
	t.Setenv("FOREMAN_TASKS_DIR", "")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DefaultSource != "github" {
		t.Errorf("shipping default_source = %q, want github", cfg.DefaultSource)
	}
	if cfg.Mentions || cfg.Budgets.ImplementerUSD != 25 || cfg.Budgets.ReviewerUSD != 10 {
		t.Errorf("shipping choices were not loaded: mentions=%t budgets=%+v", cfg.Mentions, cfg.Budgets)
	}
	if cfg.Models.Planning.Model != "claude-opus-5-5" || cfg.Models.Implementation.Model != "claude-sonnet-5" || cfg.Models.AdversarialReview.Model != "gpt-6.1-sol" {
		t.Errorf("shipping models were not loaded: %+v", cfg.Models)
	}
	if cfg.Notifications.WebhookURL != "" || len(cfg.IncludedRepos) != 0 || len(cfg.ExcludedRepos) != 0 {
		t.Error("shipping config contains personal settings")
	}
}
