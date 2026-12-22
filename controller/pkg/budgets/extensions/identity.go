package extensions

import (
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"time"

	"k8s.io/client-go/util/cert"
)

func Host(class, namespace string) string {
	return "rate-limiter-" + Suffix(class) + "." + namespace + ".svc"
}

func NewIdentity(host string) (map[string][]byte, error) {
	chain, key, err := cert.GenerateSelfSignedCertKey(host, nil, nil)
	if err != nil {
		return nil, err
	}
	_, ca := pem.Decode(chain)
	return map[string][]byte{"ca.crt": ca, "tls.crt": chain, "tls.key": key, "signing-key": []byte(rand.Text() + rand.Text())}, nil
}

func ValidIdentity(data map[string][]byte, host string, at time.Time) bool {
	pair, err := tls.X509KeyPair(data["tls.crt"], data["tls.key"])
	roots := x509.NewCertPool()
	if err != nil || len(data["signing-key"]) < 32 || !roots.AppendCertsFromPEM(data["ca.crt"]) {
		return false
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return false
	}
	_, err = leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: host, CurrentTime: at})
	return err == nil
}
