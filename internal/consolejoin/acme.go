package consolejoin

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/crypto/acme"
)

// issuer gets a certificate for one DuckDNS name from Let's Encrypt (or
// another ACME directory), proving the name with a DNS record (dns-01): no
// ports need to be open, and it works for a name that points at a home
// address.
type issuer struct {
	directory string // ACME directory URL
	keyPath   string // the ACME account key (created on first use)
	email     string // optional contact for expiry notices

	// publish and unpublish set and clear the check record; propagated
	// waits until it can be seen (or gives up, and the CA is asked anyway).
	publish    func(ctx context.Context, name, value string) error
	unpublish  func(ctx context.Context, name string) error
	propagated func(ctx context.Context, name, value string)

	step func(string) // progress, for the panel
}

// obtain returns a certificate chain (PEM) for names, and its private key
// (PEM).
func (is *issuer) obtain(ctx context.Context, names []string) (chainPEM, keyPEM []byte, err error) {
	key, err := loadOrCreateKey(is.keyPath)
	if err != nil {
		return nil, nil, fmt.Errorf("account key: %w", err)
	}
	c := &acme.Client{Key: key, DirectoryURL: is.directory, UserAgent: "block-party"}

	is.step("Signing in to Let's Encrypt")
	acct := &acme.Account{}
	if is.email != "" {
		acct.Contact = []string{"mailto:" + is.email}
	}
	if _, err := c.Register(ctx, acct, acme.AcceptTOS); err != nil && !errors.Is(err, acme.ErrAccountAlreadyExists) {
		return nil, nil, fmt.Errorf("Let's Encrypt account: %w", err)
	}

	is.step("Asking for a certificate")
	order, err := c.AuthorizeOrder(ctx, acme.DomainIDs(names...))
	if err != nil {
		return nil, nil, fmt.Errorf("new order: %w", err)
	}
	for _, u := range order.AuthzURLs {
		z, err := c.GetAuthorization(ctx, u)
		if err != nil {
			return nil, nil, fmt.Errorf("authorization: %w", err)
		}
		if z.Status == acme.StatusValid {
			continue
		}
		var chal *acme.Challenge
		for _, ch := range z.Challenges {
			if ch.Type == "dns-01" {
				chal = ch
				break
			}
		}
		if chal == nil {
			return nil, nil, fmt.Errorf("Let's Encrypt didn't offer a DNS check for %s", z.Identifier.Value)
		}
		value, err := c.DNS01ChallengeRecord(chal.Token)
		if err != nil {
			return nil, nil, err
		}
		name := z.Identifier.Value
		is.step("Publishing the check record for " + name + " on DuckDNS")
		if err := is.publish(ctx, name, value); err != nil {
			return nil, nil, err
		}
		is.step("Waiting for DuckDNS to publish it")
		is.propagated(ctx, "_acme-challenge."+name, value)
		is.step("Let's Encrypt is checking " + name)
		if _, err := c.Accept(ctx, chal); err != nil {
			_ = is.unpublish(context.WithoutCancel(ctx), name)
			return nil, nil, fmt.Errorf("start the check for %s: %w", name, err)
		}
		_, err = c.WaitAuthorization(ctx, z.URI)
		_ = is.unpublish(context.WithoutCancel(ctx), name)
		if err != nil {
			return nil, nil, fmt.Errorf("Let's Encrypt couldn't confirm %s: %w", name, err)
		}
	}

	is.step("Getting the certificate")
	if _, err := c.WaitOrder(ctx, order.URI); err != nil {
		return nil, nil, fmt.Errorf("order: %w", err)
	}
	certKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject:  pkix.Name{CommonName: names[0]},
		DNSNames: names,
	}, certKey)
	if err != nil {
		return nil, nil, err
	}
	der, _, err := c.CreateOrderCert(ctx, order.FinalizeURL, csr, true)
	if err != nil {
		return nil, nil, fmt.Errorf("certificate: %w", err)
	}
	if len(der) == 0 {
		return nil, nil, errors.New("Let's Encrypt sent no certificate")
	}
	for _, d := range der {
		chainPEM = append(chainPEM, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: d})...)
	}
	kb, err := x509.MarshalPKCS8PrivateKey(certKey)
	if err != nil {
		return nil, nil, err
	}
	return chainPEM, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb}), nil
}

// loadOrCreateKey reads an EC key from path, or makes and saves one.
func loadOrCreateKey(path string) (crypto.Signer, error) {
	if b, err := os.ReadFile(path); err == nil {
		if p, _ := pem.Decode(b); p != nil {
			if k, err := x509.ParsePKCS8PrivateKey(p.Bytes); err == nil {
				if s, ok := k.(crypto.Signer); ok {
					return s, nil
				}
			}
			if k, err := x509.ParseECPrivateKey(p.Bytes); err == nil {
				return k, nil
			}
		}
		return nil, fmt.Errorf("%s isn't a private key", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	b, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		return nil, err
	}
	if err := writeFileAtomic(path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: b})); err != nil {
		return nil, err
	}
	return k, nil
}

// writeFileAtomic writes through a temporary file, so a reader never sees a
// half-written one.
func writeFileAtomic(path string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// certInfo is what the panel needs to know about a certificate file.
type certInfo struct {
	Names   []string
	Expires time.Time
}

func readCertInfo(path string) (certInfo, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return certInfo{}, err
	}
	p, _ := pem.Decode(b)
	if p == nil {
		return certInfo{}, fmt.Errorf("%s has no certificate", path)
	}
	c, err := x509.ParseCertificate(p.Bytes)
	if err != nil {
		return certInfo{}, err
	}
	return certInfo{Names: c.DNSNames, Expires: c.NotAfter}, nil
}

func (c certInfo) covers(name string) bool {
	for _, n := range c.Names {
		if n == name {
			return true
		}
	}
	return false
}
