// Package identity gives every PC a long-lived key and a short ID derived
// from it. Two PCs trust each other by knowing each other's ID.
package identity

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base32"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	fileName = "identity.pem"
	idBytes  = 20 // 160 bits: infeasible to forge, still short enough to type
	idChars  = 32
)

// ID is the canonical form of a device ID: eight groups of four characters.
type ID string

// Identity is this PC's own key pair.
type Identity struct {
	ID   ID
	Cert tls.Certificate
}

// ParseID accepts an ID with any grouping, spacing or letter case.
func ParseID(s string) (ID, error) {
	clean := strings.Map(func(r rune) rune {
		if r == '-' || r == ' ' {
			return -1
		}
		return r
	}, strings.ToUpper(strings.TrimSpace(s)))
	if len(clean) != idChars {
		return "", fmt.Errorf("Geräte-ID %q ist ungültig: erwartet werden %d Zeichen, es sind %d", s, idChars, len(clean))
	}
	raw, err := base32.StdEncoding.DecodeString(clean)
	if err != nil {
		return "", fmt.Errorf("Geräte-ID %q ist ungültig: erlaubt sind nur A-Z und 2-7", s)
	}
	return format(raw), nil
}

// IDOf returns the ID belonging to a certificate's public key.
func IDOf(cert *x509.Certificate) ID {
	sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	return format(sum[:idBytes])
}

func format(raw []byte) ID {
	s := base32.StdEncoding.EncodeToString(raw)
	groups := make([]string, 0, idChars/4)
	for i := 0; i < len(s); i += 4 {
		groups = append(groups, s[i:i+4])
	}
	return ID(strings.Join(groups, "-"))
}

// LoadOrCreate reads the identity stored in dir, creating it on first use.
// A damaged file is an error, never silently replaced: a new key would break
// the pairing with the other PC.
func LoadOrCreate(dir string) (*Identity, error) {
	path := filepath.Join(dir, fileName)
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		if data, err = create(dir, path); err != nil {
			return nil, fmt.Errorf("Geräteschlüssel anlegen: %w", err)
		}
	} else if err != nil {
		return nil, fmt.Errorf("Geräteschlüssel lesen: %w", err)
	}
	cert, err := tls.X509KeyPair(data, data)
	if err != nil {
		return nil, fmt.Errorf("Geräteschlüssel %s ist beschädigt: %w", path, err)
	}
	return &Identity{ID: IDOf(cert.Leaf), Cert: cert}, nil
}

func create(dir, path string) ([]byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, err
	}
	// Peers check the public key only. Name and dates are never evaluated.
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "rigpool"},
		NotBefore:    time.Unix(0, 0),
		NotAfter:     time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC),
	}
	certDER, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := pem.Encode(&buf, &pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}); err != nil {
		return nil, err
	}
	if err := pem.Encode(&buf, &pem.Block{Type: "CERTIFICATE", Bytes: certDER}); err != nil {
		return nil, err
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(dir, fileName+".*") // created with mode 0600
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(buf.Bytes())
	if err = errors.Join(err, tmp.Sync(), tmp.Close()); err != nil {
		return nil, err
	}
	return buf.Bytes(), os.Rename(tmp.Name(), path)
}
