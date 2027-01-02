// Package envproxy projects opaque environment values and substitutes them at
// an isolated HTTPS egress boundary. It has no AgentTeams runtime dependencies.
package envproxy

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"math/big"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Config belongs exclusively to the trusted process. Never serialize it into
// a container's arguments, environment, labels or shared workspace.
type Config struct {
	Authority       Authority
	Fields          map[string]string
	Certificate     []byte
	PrivateKey      []byte
	Replacements    map[string]string
	Hosts           map[string]string
	ProjectListener bool   `json:",omitempty"`
	ProjectHandles  string `json:"-"`
}

// Keep the DNS suffix and standard API version path for clients that validate
// their workspace URL. Never copy userinfo, a query or an arbitrary path.
var versionPath = regexp.MustCompile(`^(/api)?(/v[0-9]+)?/?$`)

func serial() *big.Int {
	var b [16]byte
	rand.Read(b[:])
	return new(big.Int).SetBytes(b[:])
}

// Project creates a fresh trust root and independent tokens on each launch.
// Only the returned environment and the public certificate go to the client.
func Project(values map[string]string) (map[string]string, *Config, error) {
	env := map[string]string{}
	config := &Config{Fields: make(map[string]string), Replacements: make(map[string]string), Hosts: make(map[string]string)}
	for name, value := range values {
		if value == "" || strings.ContainsAny(value, "\r\n\x00") {
			return nil, nil, errors.New("invalid HTTPS credential")
		}
		var nonce [32]byte
		rand.Read(nonce[:])
		if strings.HasSuffix(strings.ToUpper(name), "_BASE_URL") {
			u, err := url.Parse(value)
			if err != nil || u.Scheme != "https" || u.Host == "" || u.Host != u.Hostname() ||
				u.User != nil || u.RawQuery != "" || u.Fragment != "" || !versionPath.MatchString(u.EscapedPath()) {
				return nil, nil, errors.New("unsupported private HTTPS base URL")
			}
			_, suffix, _ := strings.Cut(u.Host, ".")
			alias := "atp-" + hex.EncodeToString(nonce[:16])
			if suffix != "" {
				alias += "." + suffix
			}
			config.Hosts[alias] = u.Host
			u.Host = alias
			env[name] = u.String()
			continue
		}
		token := "atp_" + hex.EncodeToString(nonce[:])
		env[name] = token
		config.Fields[token] = name
		config.Replacements[token] = value
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	now := time.Now()
	root := &x509.Certificate{
		SerialNumber: serial(),
		Subject:      pkix.Name{CommonName: "Isolated HTTPS environment"},
		NotBefore:    now.Add(-time.Hour), NotAfter: now.AddDate(1, 0, 0),
		IsCA: true, BasicConstraintsValid: true, MaxPathLenZero: true,
		KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, root, root, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	config.Certificate = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	config.PrivateKey, err = x509.MarshalECPrivateKey(key)
	return env, config, err
}
