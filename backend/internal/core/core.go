// Package core finds OpenEverest core and reads the caller's token, the way
// the OpenEverest extension contract (openeverest/openeverest, api/contract,
// ENVIRONMENT.md) says every extension does.
//
// Core publishes nothing for its extensions to discover: whoever installs the
// plugin tells it where core is.
//
//   - OPENEVEREST_URL (chart value openeverest.url): the base URL of core's
//     API server, scheme included.
//   - OPENEVEREST_NAMESPACE (chart value openeverest.namespace): the
//     namespace core runs in.
//
// When OPENEVEREST_NAMESPACE is unset, core is assumed to run beside the
// plugin, in its own namespace (POD_NAMESPACE, which the chart sets from the
// downward API). When OPENEVEREST_URL is unset, the URL is core's default
// Service in that namespace, http://openeverest-server.<namespace>.svc:8080.
//
// Locate is the same logic as contract.LocateCore in
// github.com/openeverest/openeverest/api/v2; switch to it once that module is
// released.
package core

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

const (
	// URLEnv and NamespaceEnv are the contract's variables; the chart sets
	// them from URLValue and NamespaceValue.
	URLEnv       = "OPENEVEREST_URL"
	NamespaceEnv = "OPENEVEREST_NAMESPACE"
	// PodNamespaceEnv is the namespace this pod runs in, from the downward
	// API.
	PodNamespaceEnv = "POD_NAMESPACE"

	URLValue       = "openeverest.url"
	NamespaceValue = "openeverest.namespace"

	// The name and port of the API server's Service when the core chart's
	// values leave them alone and server TLS is off.
	defaultService = "openeverest-server"
	defaultPort    = 8080

	// workloadAudiencePrefix starts the default audience of the projected
	// ServiceAccount tokens exchanged at POST /v1/auth/token.
	workloadAudiencePrefix = "openeverest-workload:"

	// DelegatedTokenHeader carries, on every request core's plugin proxy
	// forwards for a signed-in user, the delegated user token core mints
	// for that request. The proxy drops any value the caller sent.
	DelegatedTokenHeader = "OpenEverest-Delegated-Token"
)

// Location is where the plugin finds core, and where each part of it came
// from, so that errors can say what to set.
type Location struct {
	// URL is the API server's base URL, scheme included, with no trailing
	// slash.
	URL string
	// URLFrom is URLEnv when that variable set URL, or empty when URL is the
	// default for Namespace.
	URLFrom string
	// Namespace is the namespace core runs in.
	Namespace string
	// NamespaceFrom is the variable that set Namespace.
	NamespaceFrom string
}

// Locate works out where core is from the environment getenv, such as
// os.Getenv, reads: the namespace is OPENEVEREST_NAMESPACE, else
// POD_NAMESPACE; the URL is OPENEVEREST_URL, else core's default Service in
// that namespace. Values are trimmed, and an empty value is unset. It never
// reads service-link variables and never assumes a namespace.
func Locate(getenv func(string) string) (Location, error) {
	var loc Location
	for _, env := range []string{NamespaceEnv, PodNamespaceEnv} {
		if ns := strings.TrimSpace(getenv(env)); ns != "" {
			loc.Namespace, loc.NamespaceFrom = ns, env
			break
		}
	}
	if loc.Namespace == "" {
		return Location{}, fmt.Errorf("the namespace OpenEverest runs in is unknown: set %s (Helm value %s), or %s to the namespace this plugin runs in when OpenEverest runs there too",
			NamespaceEnv, NamespaceValue, PodNamespaceEnv)
	}

	raw := strings.TrimSpace(getenv(URLEnv))
	if raw == "" {
		loc.URL = DefaultURL(loc.Namespace)
		return loc, nil
	}
	if err := checkURL(raw); err != nil {
		return Location{}, fmt.Errorf("%s %q (Helm value %s): %w", URLEnv, raw, URLValue, err)
	}
	loc.URL, loc.URLFrom = strings.TrimRight(raw, "/"), URLEnv
	return loc, nil
}

// DefaultURL is the API server's in-cluster URL when core runs in namespace
// with the core chart's default Service.
func DefaultURL(namespace string) string {
	return fmt.Sprintf("http://%s.%s.svc:%d", defaultService, namespace, defaultPort)
}

// DefaultWorkloadAudience is the audience the API server expects, unless its
// chart sets another, on the projected ServiceAccount tokens exchanged at
// POST /v1/auth/token, when core runs in namespace.
func DefaultWorkloadAudience(namespace string) string {
	return workloadAudiencePrefix + namespace
}

// checkURL accepts an absolute http or https URL with a host and no query or
// fragment.
func checkURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return errors.New("not a URL")
	}
	switch {
	case u.Scheme != "http" && u.Scheme != "https":
		return errors.New("must start with http:// or https://")
	case u.Host == "":
		return errors.New("has no host")
	case u.RawQuery != "" || u.Fragment != "":
		return errors.New("must not have a query or a fragment")
	}
	return nil
}

// URLHint is the sentence to add to an error reaching the API server, such as
// a refused connection, a failed DNS lookup or an untrusted certificate:
// where the plugin looked, and what to set.
func (l Location) URLHint() string {
	if l.URLFrom == "" {
		return fmt.Sprintf("OpenEverest's API server was expected at %s, the default for OpenEverest in namespace %s (from %s); if it runs elsewhere, or serves TLS, set %s (Helm value %s) to its URL",
			l.URL, l.Namespace, l.NamespaceFrom, URLEnv, URLValue)
	}
	return fmt.Sprintf("OpenEverest's API server was expected at %s (from %s); check %s (Helm value %s)",
		l.URL, l.URLFrom, URLEnv, URLValue)
}

// AudienceHint is the sentence to add to a 401 from POST /v1/auth/token: the
// audience the ServiceAccount token should be projected with, and what sets
// it.
func (l Location) AudienceHint() string {
	return fmt.Sprintf("the API server accepts ServiceAccount tokens projected with the audience %s by default, for OpenEverest in namespace %s (from %s); if OpenEverest runs in another namespace, set %s (Helm value %s)",
		DefaultWorkloadAudience(l.Namespace), l.Namespace, l.NamespaceFrom, NamespaceEnv, NamespaceValue)
}

// UserToken returns the token to call the OpenEverest API with on behalf of
// the signed-in user: the delegated user token core's plugin proxy forwards,
// or, for a request that did not come through the proxy (such as one through
// a port-forward during development), its own bearer token. The proxy never
// forwards the caller's Authorization header.
func UserToken(r *http.Request) string {
	if v := strings.TrimSpace(r.Header.Get(DelegatedTokenHeader)); v != "" {
		return v
	}
	if v, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
		return strings.TrimSpace(v)
	}
	return ""
}
