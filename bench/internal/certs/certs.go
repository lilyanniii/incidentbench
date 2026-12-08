// Package certs creates the TLS material a target declares in target.yaml: a
// bench CA, a valid serving certificate per Secret and, where asked, an
// already-expired twin that certificate-expiry scenarios swap in.
package certs

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"incidentbench/internal/config"
)

// Ensure creates any missing Secrets. With force, it regenerates all of them.
// It returns the names of Secrets it wrote.
func Ensure(ctx context.Context, cs kubernetes.Interface, ns string, s config.Setup, force bool) ([]string, error) {
	if s.CASecret == "" || len(s.Certificates) == 0 {
		return nil, nil
	}
	secrets := cs.CoreV1().Secrets(ns)
	exists := func(name string) bool {
		_, err := secrets.Get(ctx, name, metav1.GetOptions{})
		return err == nil
	}
	missing := !exists(s.CASecret)
	for _, c := range s.Certificates {
		missing = missing || !exists(c.Secret) || (c.ExpiredSecret != "" && !exists(c.ExpiredSecret))
	}
	if !missing && !force {
		return nil, nil
	}

	caKey, caCert, caPEM, err := newCA()
	if err != nil {
		return nil, err
	}
	var written []string
	put := func(sec *corev1.Secret) error {
		sec.Namespace = ns
		_, err := secrets.Create(ctx, sec, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
			_, err = secrets.Update(ctx, sec, metav1.UpdateOptions{})
		}
		if err == nil {
			written = append(written, sec.Name)
		}
		return err
	}
	if err := put(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: s.CASecret},
		Data:       map[string][]byte{"ca.crt": caPEM},
	}); err != nil {
		return written, err
	}
	now := time.Now()
	for _, c := range s.Certificates {
		crt, key, err := leaf(caKey, caCert, c.DNSNames, now.Add(-time.Hour), now.AddDate(1, 0, 0))
		if err != nil {
			return written, err
		}
		if err := put(tlsSecret(c.Secret, crt, key, caPEM)); err != nil {
			return written, err
		}
		if c.ExpiredSecret != "" {
			// Valid for 90 days, ending yesterday: exactly what a missed renewal looks like.
			crt, key, err := leaf(caKey, caCert, c.DNSNames, now.AddDate(0, 0, -91), now.AddDate(0, 0, -1))
			if err != nil {
				return written, err
			}
			if err := put(tlsSecret(c.ExpiredSecret, crt, key, caPEM)); err != nil {
				return written, err
			}
		}
	}
	return written, nil
}

func tlsSecret(name string, crt, key, ca []byte) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Type:       corev1.SecretTypeTLS,
		Data:       map[string][]byte{"tls.crt": crt, "tls.key": key, "ca.crt": ca},
	}
}

func newCA() (*ecdsa.PrivateKey, *x509.Certificate, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, nil, err
	}
	tpl := &x509.Certificate{
		SerialNumber:          serial(),
		Subject:               pkix.Name{CommonName: "incidentbench CA"},
		NotBefore:             time.Now().AddDate(-1, 0, 0),
		NotAfter:              time.Now().AddDate(10, 0, 0),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, nil, err
	}
	return key, cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), nil
}

func leaf(caKey *ecdsa.PrivateKey, ca *x509.Certificate, dns []string, notBefore, notAfter time.Time) (crtPEM, keyPEM []byte, err error) {
	if len(dns) == 0 {
		return nil, nil, fmt.Errorf("certificate needs at least one dns_names entry")
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	tpl := &x509.Certificate{
		SerialNumber: serial(),
		Subject:      pkix.Name{CommonName: dns[0]},
		DNSNames:     dns,
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, ca, &key.PublicKey, caKey)
	if err != nil {
		return nil, nil, err
	}
	kb, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), nil
}

func serial() *big.Int {
	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	if err != nil {
		panic("crypto/rand: " + err.Error()) // no entropy: nothing downstream can work
	}
	return n
}
