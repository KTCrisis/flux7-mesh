package registry

import (
	"regexp"
	"strings"
	"testing"
)

func registryOf(names ...string) *Registry {
	r := New()
	for _, n := range names {
		r.LoadManual(&Tool{Name: n, Source: "mcp"})
	}
	return r
}

func TestPublicNameFitsStrictClients(t *testing.T) {
	strict := regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
	for in, want := range map[string]string{
		"weather.weather_forecast": "weather_weather_forecast",
		"gmail-marc.gmail_read":    "gmail-marc_gmail_read",
		"terraform.__dispatch":     "terraform___dispatch",
		"get_order":                "get_order",
		"a/b:c d.é":                "a_b_c_d__",
	} {
		got := PublicName(in)
		if got != want {
			t.Errorf("PublicName(%q) = %q, want %q", in, got, want)
		}
		if !strict.MatchString(got) {
			t.Errorf("PublicName(%q) = %q, refused by a strict client", in, got)
		}
	}
}

func TestPublicNamesRoundTrip(t *testing.T) {
	all := []string{"searxng.searxng_web_search", "gmail-marc.gmail_read", "tf.__dispatch", "get_order", "mesh.catalog"}
	p := registryOf(all[:4]...).PublicNames("mesh.catalog")
	for _, name := range all {
		for _, spelling := range []string{p.Public(name), name} {
			got, err := p.Canonical(spelling)
			if err != nil || got != name {
				t.Errorf("Canonical(%q) = %q, %v; want %q", spelling, got, err, name)
			}
		}
	}
	// unknown: left to the caller, which refuses it or hands it to a dispatcher
	if got, err := p.Canonical("tf.destroy"); got != "tf.destroy" || err != nil {
		t.Errorf("unknown name altered: %q, %v", got, err)
	}
}

// Two tools with the same public name must never be taken for one another.
func TestSharedPublicNameIsNotGuessed(t *testing.T) {
	p := registryOf("a.b_c", "a_b.c", "x.y", "x_y").PublicNames()

	for _, name := range []string{"a.b_c", "a_b.c", "x.y", "x_y"} {
		if got := p.Public(name); got != name {
			t.Errorf("%s listed as %s, a name it shares", name, got)
		}
		if got, err := p.Canonical(name); err != nil || got != name {
			t.Errorf("Canonical(%q) = %q, %v", name, got, err)
		}
	}
	_, err := p.Canonical("a_b_c")
	if err == nil || !strings.Contains(err.Error(), "a.b_c or a_b.c") {
		t.Errorf("a shared name was resolved, or the error does not name the tools: %v", err)
	}
}

func TestReservedNamesCountAsShared(t *testing.T) {
	p := registryOf("grant_list").PublicNames("grant.list")
	if got := p.Public("grant.list"); got != "grant.list" {
		t.Errorf("reserved name listed as %s, the name of a registered tool", got)
	}
}

func TestPublicNameWarningsAreLoggedOnce(t *testing.T) {
	r := registryOf("a.b")
	if !r.firstWarning("k") || r.firstWarning("k") {
		t.Error("a warning must be logged the first time only")
	}
}
