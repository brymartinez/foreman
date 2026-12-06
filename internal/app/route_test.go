package app

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/brymartinez/foreman/internal/routing"
	"github.com/brymartinez/foreman/internal/task"
)

func starterRouting(t *testing.T) *routing.Config {
	t.Helper()
	c, err := routing.Load("../../defaults/routing.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestRouteUsesConfiguredDefaultWithoutSelector(t *testing.T) {
	f := newFixture()
	f.app.Routing = starterRouting(t)
	f.app.RoutingDefaults = routing.Defaults{task.Claude: {Model: "opus", PlanModel: "sonnet"}}
	d, err := f.app.Route(context.Background(), RouteRequest{Repo: "testorg/example", Issue: 825})
	if err != nil || d.Profile == nil || d.Profile.Agent != task.Claude || d.Profile.Name != "claude" || !strings.Contains(d.Reason, "default") {
		t.Fatalf("decision = %+v, %v", d, err)
	}
	if f.app.Selector != nil {
		t.Fatal("routing should not require or call a selector")
	}
}

func TestRouteOffWhenNoConfig(t *testing.T) {
	if _, err := (App{}).Route(context.Background(), RouteRequest{}); !errors.Is(err, ErrRoutingOff) {
		t.Fatalf("got %v, want ErrRoutingOff", err)
	}
}

func TestRouteInvalidConfigIsError(t *testing.T) {
	f := newFixture()
	f.app.RoutingErr = errors.New("routing.yaml: default: unknown profile \"gpt\"")
	if _, err := f.app.Route(context.Background(), RouteRequest{}); err == nil || !strings.Contains(err.Error(), "routing.yaml") {
		t.Fatalf("got %v, want the load error", err)
	}
}
