package consolejoin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// DuckDNS is the free dynamic DNS service the panel uses for console joins:
// it points the name at this container's home address and, while getting a
// certificate, publishes the check record Let's Encrypt looks up. Its API is
// one GET: https://www.duckdns.org/update?domains=NAME&token=TOKEN&...,
// answering "OK" or "KO".

const duckDNSURL = "https://www.duckdns.org/update"

// duckDNSSuffix is what every DuckDNS name ends in.
const duckDNSSuffix = ".duckdns.org"

var subdomainRe = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

// normalizeName accepts "myname", "myname.duckdns.org" or a pasted URL and
// returns the full name ("myname.duckdns.org") and the part DuckDNS calls
// the domain ("myname").
func normalizeName(s string) (full, sub string, err error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	}
	if i := strings.IndexAny(s, "/:?#"); i >= 0 {
		s = s[:i]
	}
	s = strings.TrimSuffix(s, ".")
	s = strings.TrimSuffix(s, duckDNSSuffix)
	if !subdomainRe.MatchString(s) {
		return "", "", errors.New("enter your DuckDNS name, like myblockparty or myblockparty.duckdns.org")
	}
	return s + duckDNSSuffix, s, nil
}

var tokenRe = regexp.MustCompile(`^[0-9a-fA-F-]{20,64}$`)

func validToken(t string) bool { return tokenRe.MatchString(strings.TrimSpace(t)) }

// errDuckDNSRefused is DuckDNS's "KO": a wrong token, or a name that isn't
// on that account.
var errDuckDNSRefused = errors.New("DuckDNS turned it down: check the token, and that the name is on that DuckDNS account")

type duckDNS struct {
	base   string // update URL
	client *http.Client
}

func newDuckDNS(base string) *duckDNS {
	if base == "" {
		base = duckDNSURL
	}
	return &duckDNS{base: base, client: &http.Client{Timeout: 20 * time.Second}}
}

func (d *duckDNS) call(ctx context.Context, sub, token string, extra url.Values) error {
	q := url.Values{"domains": {sub}, "token": {token}}
	for k, v := range extra {
		q[k] = v
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.base+"?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	res, err := d.client.Do(req)
	if err != nil {
		return fmt.Errorf("couldn't reach DuckDNS: %w", err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
	body := strings.TrimSpace(string(b))
	switch {
	case res.StatusCode != http.StatusOK:
		return fmt.Errorf("DuckDNS answered %s", res.Status)
	case strings.HasPrefix(body, "OK"):
		return nil
	case strings.HasPrefix(body, "KO"):
		return errDuckDNSRefused
	default:
		return fmt.Errorf("DuckDNS answered %q", body)
	}
}

// setIP points the name at ip.
func (d *duckDNS) setIP(ctx context.Context, sub, token, ip string) error {
	return d.call(ctx, sub, token, url.Values{"ip": {ip}})
}

// setTXT publishes value as the name's TXT record (also answered for
// _acme-challenge.<name>, which is where Let's Encrypt looks).
func (d *duckDNS) setTXT(ctx context.Context, sub, token, value string) error {
	return d.call(ctx, sub, token, url.Values{"txt": {value}, "verbose": {"true"}})
}

// clearTXT removes the TXT record again.
func (d *duckDNS) clearTXT(ctx context.Context, sub, token string) error {
	return d.call(ctx, sub, token, url.Values{"txt": {"removed"}, "clear": {"true"}})
}
