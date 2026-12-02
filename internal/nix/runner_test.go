package nix

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRunnerPublicCacheDefaultsAndOptOut(t *testing.T) {
	t.Setenv("NIXPM_NO_PUBLIC_CACHE", "")
	t.Setenv("NIXPM_SUBSTITUTERS", "")

	// Default: includes https://cache.nixpm.org
	r := NewRunner([]string{"https://team.example.com"}, nil)
	subs := r.EffectiveSubstituters()
	if len(subs) != 2 || subs[0] != "https://team.example.com" || subs[1] != DefaultPublicCacheURL {
		t.Fatalf("unexpected default substituters: %+v", subs)
	}

	// Explicit opt-out via Runner.UsePublicCache = false
	r.UsePublicCache = false
	subs = r.EffectiveSubstituters()
	if len(subs) != 1 || subs[0] != "https://team.example.com" {
		t.Fatalf("expected public cache excluded when UsePublicCache=false, got: %+v", subs)
	}

	// Opt-out via NIXPM_NO_PUBLIC_CACHE=1
	r.UsePublicCache = true
	t.Setenv("NIXPM_NO_PUBLIC_CACHE", "1")
	subs = r.EffectiveSubstituters()
	if len(subs) != 1 || subs[0] != "https://team.example.com" {
		t.Fatalf("expected public cache excluded when NIXPM_NO_PUBLIC_CACHE=1, got: %+v", subs)
	}

	// Offline mode omits public cache and emits --offline
	t.Setenv("NIXPM_NO_PUBLIC_CACHE", "")
	r.Offline = true
	if got := r.EffectiveSubstituters(); len(got) != 1 {
		t.Fatalf("expected offline mode to omit default public cache, got: %+v", got)
	}
	opts := strings.Join(r.commonOpts(), " ")
	if !strings.Contains(opts, "--offline") {
		t.Fatalf("expected --offline in commonOpts, got: %s", opts)
	}
}

func TestFilterUncachedPaths(t *testing.T) {
	cachedHash := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	uncachedHash := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead && r.URL.Path == "/"+cachedHash+".narinfo" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	r := NewRunner(nil, nil)
	in := []string{
		"/nix/store/" + cachedHash + "-nodejs-22.0.0",
		"/nix/store/" + uncachedHash + "-nixpm-js-express-5.3.0",
	}
	got, err := r.FilterUncachedPaths(srv.URL, in)
	if err != nil {
		t.Fatalf("FilterUncachedPaths failed: %v", err)
	}
	if len(got) != 1 || got[0] != in[1] {
		t.Fatalf("expected only uncached nixpm path %q, got %+v", in[1], got)
	}
}
