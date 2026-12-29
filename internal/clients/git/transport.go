package git

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/go-git/go-git/v5/plumbing/protocol/packp"
	"github.com/go-git/go-git/v5/plumbing/transport"
	gitclient "github.com/go-git/go-git/v5/plumbing/transport/client"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/krateo-platformops/provider-runtime/pkg/ratelimit/httpsignal"
)

// defaultClient is the go-git client for every http and https remote. It is the only way the
// rate-limit governor hears from a git server: go-git does not expose response headers, so the
// signal has to be read in the HTTP transport underneath it.
var defaultClient = newSignalClient(nil)

// insecureTLS is the base transport for remotes with spec.insecure set. It is shared rather than
// built per session, so those remotes reuse connections like every other remote.
var insecureTLS = newInsecureTLS()

// init installs defaultClient before main runs, so no goroutine can be inside a go-git operation
// yet and transportMu is not needed. Only the two HTTP schemes change: ssh, git and file keep
// go-git's own clients, and they have no HTTP response to read a signal from.
func init() {
	gitclient.InstallProtocol("http", defaultClient)
	gitclient.InstallProtocol("https", defaultClient)
}

func newInsecureTLS() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	if t.TLSClientConfig == nil {
		t.TLSClientConfig = &tls.Config{}
	}
	t.TLSClientConfig.InsecureSkipVerify = true // #nosec G402 -- only for a remote whose spec.insecure asks for it.
	return t
}

// signalClient is a go-git transport whose HTTP requests go through httpsignal.Transport. A signal
// reaches the governor only when the request carries the context the runtime handed to Connect or
// the ExternalClient method, so every remote operation here must use go-git's Context form.
//
// It exists because githttp.NewClient alone can't do this. When an endpoint sets InsecureSkipTLS,
// go-git asserts that the client's Transport is an *http.Transport so it can clone and reconfigure
// it, and fails the session for any wrapper. So signalClient holds one client per TLS mode and
// clears the option from the endpoint, and go-git never needs to reconfigure anything.
//
// git-provider sets no other per-endpoint transport option (CABundle, ClientCert, ProxyOptions).
// Setting one means adding a mode here: go-git fails the session with the same assertion.
type signalClient struct {
	verified transport.Transport
	insecure transport.Transport
}

// newSignalClient returns a client using jar, which may be nil.
func newSignalClient(jar http.CookieJar) *signalClient {
	client := func(base http.RoundTripper) transport.Transport {
		return githttp.NewClient(&http.Client{
			Jar:           jar,
			Transport:     httpsignal.NewTransport(base),
			CheckRedirect: checkRedirect(jar != nil),
		})
	}
	return &signalClient{verified: client(nil), insecure: client(insecureTLS)}
}

// redirectRefused is a redirect that is not followed, because it would take a credential to another
// server than the one the url names. It names the target's host and nothing else of its url.
type redirectRefused struct{ host string }

func (r *redirectRefused) Error() string {
	return fmt.Sprintf("the server redirected to %s; the credential is not sent there. If the repository has moved, put its new url in the resource.", r.host)
}

// checkRedirect is the CheckRedirect of the HTTP clients; go-git calls it after its own check. A
// session that uses a credential (cookies says it has a cookie file) follows a redirect only to the
// same server: same scheme, host and port as the first request, or from http to https on the same
// host with the default ports. A session without one follows it wherever it goes.
func checkRedirect(cookies bool) func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		first := via[0]
		credential := cookies || first.URL.User != nil ||
			first.Header.Get("Authorization") != "" || first.Header.Get("Cookie") != ""
		if !credential || sameServer(first.URL, req.URL) {
			return nil
		}
		return &redirectRefused{host: req.URL.Host}
	}
}

func sameServer(from, to *url.URL) bool {
	host := func(u *url.URL) string { return strings.TrimSuffix(strings.ToLower(u.Hostname()), ".") }
	port := func(u *url.URL) string {
		if p := u.Port(); p != "" {
			return p
		}
		if strings.EqualFold(u.Scheme, "https") {
			return "443"
		}
		return "80"
	}
	if host(from) != host(to) {
		return false
	}
	if strings.EqualFold(from.Scheme, to.Scheme) {
		return port(from) == port(to)
	}
	return strings.EqualFold(from.Scheme, "http") && strings.EqualFold(to.Scheme, "https") &&
		port(from) == "80" && port(to) == "443"
}

// A redirect is followed only on the first request of a session, the one that lists the references.
// A refused one is returned as it is: the error net/http wraps around it carries the whole url of the
// target.
func redirectError(err error) error {
	var refused *redirectRefused
	if errors.As(err, &refused) {
		return refused
	}
	return err
}

type uploadPackSession struct{ transport.UploadPackSession }

func (s uploadPackSession) AdvertisedReferences() (*packp.AdvRefs, error) {
	return s.AdvertisedReferencesContext(context.TODO())
}

func (s uploadPackSession) AdvertisedReferencesContext(ctx context.Context) (*packp.AdvRefs, error) {
	refs, err := s.UploadPackSession.AdvertisedReferencesContext(ctx)
	return refs, redirectError(err)
}

type receivePackSession struct{ transport.ReceivePackSession }

func (s receivePackSession) AdvertisedReferences() (*packp.AdvRefs, error) {
	return s.AdvertisedReferencesContext(context.TODO())
}

func (s receivePackSession) AdvertisedReferencesContext(ctx context.Context) (*packp.AdvRefs, error) {
	refs, err := s.ReceivePackSession.AdvertisedReferencesContext(ctx)
	return refs, redirectError(err)
}

// pick returns the client for ep's TLS mode and the endpoint to give it. The endpoint is a copy
// when it changes, because the caller's belongs to go-git.
func (c *signalClient) pick(ep *transport.Endpoint) (transport.Transport, *transport.Endpoint) {
	if !ep.InsecureSkipTLS {
		return c.verified, ep
	}
	cleared := *ep
	cleared.InsecureSkipTLS = false
	return c.insecure, &cleared
}

func (c *signalClient) NewUploadPackSession(ep *transport.Endpoint, auth transport.AuthMethod) (transport.UploadPackSession, error) {
	client, ep := c.pick(ep)
	s, err := client.NewUploadPackSession(ep, auth)
	if err != nil {
		return nil, err
	}
	return uploadPackSession{s}, nil
}

func (c *signalClient) NewReceivePackSession(ep *transport.Endpoint, auth transport.AuthMethod) (transport.ReceivePackSession, error) {
	client, ep := c.pick(ep)
	s, err := client.NewReceivePackSession(ep, auth)
	if err != nil {
		return nil, err
	}
	return receivePackSession{s}, nil
}
