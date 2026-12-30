package registry

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/gianyrox/x402-research-gateway/internal/config"
)

// The response in testdata is made up, in the shape Europe PMC documents for
// /search. Nothing in this file touches the network: every request is
// answered by fakeUpstream, including the DNS failures.

const epmcBase = "https://www.ebi.ac.uk/europepmc/webservices/rest"

type fakeUpstream struct {
	seen    []string
	respond func(*http.Request) (*http.Response, error)
}

func (f *fakeUpstream) RoundTrip(r *http.Request) (*http.Response, error) {
	f.seen = append(f.seen, r.Method+" "+r.URL.String())
	return f.respond(r)
}

func answer(r *http.Request, status int, body string, header ...string) (*http.Response, error) {
	h := http.Header{}
	for i := 0; i+1 < len(header); i += 2 {
		h.Set(header[i], header[i+1])
	}
	return &http.Response{
		StatusCode: status, Header: h, Request: r,
		Body: io.NopCloser(strings.NewReader(body)),
	}, nil
}

func noSuchHost(host string) error {
	return &net.OpError{Op: "dial", Net: "tcp",
		Err: &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}}
}

func savedSearch(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("testdata/europepmc_search.json")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// europePMC returns the entry as the shipped registry has it, reduced to the
// one check under test.
func europePMC(t *testing.T) *Registry {
	t.Helper()
	shipped, err := Load("../../config/providers.yaml")
	if err != nil {
		t.Fatal(err)
	}
	src, ok := shipped.Get("europe-pmc")
	if !ok {
		t.Fatal("europe-pmc is not in the registry")
	}
	p := *src
	p.DocumentationURL, p.Rights.TermsURL, p.LastVerified = "", "", ""
	r := &Registry{File: File{Providers: []Provider{p}}, byID: map[string]*Provider{}}
	r.byID[p.ProviderID] = &r.Providers[0]
	return r
}

func runCheck(t *testing.T, r *Registry, f *fakeUpstream) *Provider {
	t.Helper()
	v := newTestVerifier()
	v.Client = &http.Client{Transport: f}
	if _, err := v.Verify(context.Background(), r, nil); err != nil {
		t.Fatal(err)
	}
	return &r.Providers[0]
}

// likeEuropePMC answers a search and redirects the bare base to an internal
// host, which is what the daily check met from October to December 2026.
func likeEuropePMC(t *testing.T) *fakeUpstream {
	body := savedSearch(t)
	return &fakeUpstream{respond: func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Host == "rest-api-live.europepmc.org":
			return nil, noSuchHost(r.URL.Host)
		case strings.HasSuffix(r.URL.Path, "/search"):
			return answer(r, 200, body)
		default:
			return answer(r, 302, "", "Location", "http://rest-api-live.europepmc.org/europepmc/webservices/rest/")
		}
	}}
}

func TestEuropePMCCheckMakesARealSearch(t *testing.T) {
	r := europePMC(t)
	f := likeEuropePMC(t)
	r.Providers[0].Stale, r.Providers[0].StaleKind = true, FailureBadRedirect
	p := runCheck(t, r, f)
	if p.Stale || p.StaleKind != "" || p.StaleReason != "" {
		t.Errorf("a working search must clear the flag, got %q %q", p.StaleKind, p.StaleReason)
	}
	if p.LastVerified != "2026-08-17" {
		t.Errorf("last_verified = %q, want the check date", p.LastVerified)
	}
	if len(f.seen) != 1 || f.seen[0] != "GET "+p.ProbeURL {
		t.Errorf("want exactly the one search, got %v", f.seen)
	}
}

// Without a probe_url the same upstream still fails the bare check, and the
// kind says the address answered rather than that it is gone.
func TestBareBaseURLRedirectIsNotADeadAddress(t *testing.T) {
	r := europePMC(t)
	r.Providers[0].ProbeURL, r.Providers[0].ProbeExpect = "", ""
	p := runCheck(t, r, likeEuropePMC(t))
	if !p.Stale || p.StaleKind != FailureBadRedirect {
		t.Errorf("stale=%v kind=%q, want bad_redirect (%s)", p.Stale, p.StaleKind, p.StaleReason)
	}
}

func TestProbeFailureKinds(t *testing.T) {
	status := func(code int, body string) func(*http.Request) (*http.Response, error) {
		return func(r *http.Request) (*http.Response, error) { return answer(r, code, body) }
	}
	fail := func(err error) func(*http.Request) (*http.Response, error) {
		return func(*http.Request) (*http.Response, error) { return nil, err }
	}
	for name, tc := range map[string]struct {
		respond func(*http.Request) (*http.Response, error)
		want    FailureKind
	}{
		"timeout":             {fail(context.DeadlineExceeded), FailureTemporary},
		"resolver timeout":    {fail(&net.DNSError{Err: "i/o timeout", IsTimeout: true}), FailureTemporary},
		"500":                 {status(500, ""), FailureTemporary},
		"502":                 {status(502, "bad gateway"), FailureTemporary},
		"connection refused":  {fail(errors.New("connection refused")), FailureUnreachable},
		"no such host":        {fail(noSuchHost("www.ebi.ac.uk")), FailureDeadAddress},
		"404":                 {status(404, ""), FailureDeadAddress},
		"410":                 {status(410, ""), FailureDeadAddress},
		"400":                 {status(400, ""), FailureUnexpectedResponse},
		"error page as a 200": {status(200, "<html>maintenance</html>"), FailureUnexpectedResponse},
		"rate limited":        {status(429, ""), ""},
		"forbidden":           {status(403, ""), ""},
	} {
		t.Run(name, func(t *testing.T) {
			p := runCheck(t, europePMC(t), &fakeUpstream{respond: tc.respond})
			if p.StaleKind != tc.want || p.Stale != (tc.want != "") {
				t.Errorf("stale=%v kind=%q, want %q (%s)", p.Stale, p.StaleKind, tc.want, p.StaleReason)
			}
			if p.Stale && p.LastVerified != "" {
				t.Errorf("a failed check recorded last_verified %q", p.LastVerified)
			}
			if p.Stale && !strings.Contains(p.StaleReason, "probe_url") {
				t.Errorf("reason should name the check, got %q", p.StaleReason)
			}
		})
	}
}

// Several failed checks: the entry carries the one that most needs a human.
func TestWorstFailureKindWins(t *testing.T) {
	res := VerifyResult{Checks: []CheckResult{
		{Kind: "documentation_url", Failure: FailureTemporary, Status: 503},
		{Kind: "probe_url", Failure: FailureDeadAddress, Status: 404},
		{Kind: "terms_url", Failure: FailureUnreachable, Err: "refused"},
	}}
	if got := res.FailureKind(); got != FailureDeadAddress {
		t.Errorf("kind = %q, want dead_address", got)
	}
}

// The probe is only worth something while it is the call the gateway makes.
// If epmc-search moves, this fails until probe_url moves with it.
func TestEuropePMCProbeMatchesTheSearchRoute(t *testing.T) {
	// The route files do not load without one. Nothing here pays anybody.
	t.Setenv("RECIPIENT_ADDRESS", "0x0000000000000000000000000000000000000001")
	p := &europePMC(t).Providers[0]
	probe, err := url.Parse(p.ProbeURL)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"../../config/routes.yaml", "../../config/routes.hetzner.yaml"} {
		cfg, err := config.LoadFromFile(file)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, rt := range cfg.Routes {
			if rt.ID != "epmc-search" {
				continue
			}
			found = true
			if want := rt.Upstream.BaseURL + rt.Upstream.Path; !strings.HasPrefix(p.ProbeURL, want+"?") {
				t.Errorf("%s: probe_url %q does not call %q", file, p.ProbeURL, want)
			}
			for k, v := range rt.Upstream.QueryParams {
				if probe.Query().Get(k) != v {
					t.Errorf("%s: probe_url sends %s=%q, the route sends %q", file, k, probe.Query().Get(k), v)
				}
			}
			for k := range probe.Query() {
				if !strings.Contains(" "+strings.Join(rt.Upstream.PassThrough, " ")+" ", " "+k+" ") {
					t.Errorf("%s: probe_url sends %q, which the route never passes on", file, k)
				}
			}
		}
		if !found {
			t.Errorf("%s: no epmc-search route", file)
		}
	}
	if !strings.HasPrefix(p.ProbeURL, epmcBase+"/") || p.BaseURL != epmcBase {
		t.Errorf("probe_url and base_url disagree: %q, %q", p.ProbeURL, p.BaseURL)
	}
}

func TestProbeURLValidation(t *testing.T) {
	for name, tc := range map[string]struct{ probe, expect, want string }{
		"template":             {"https://example.org/{id}", "", "probe_url"},
		"not a URL":            {"same as arXiv", "", "probe_url"},
		"expect without probe": {"", "resultList", "probe_expect"},
	} {
		p := europePMC(t).Providers[0]
		p.ProbeURL, p.ProbeExpect = tc.probe, tc.expect
		if err := errors.Join(p.Validate()...); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: want an error naming %s, got %v", name, tc.want, err)
		}
	}
}
