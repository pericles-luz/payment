package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ia-dev-sindireceita/payment/internal/adapters/bank"
	"github.com/ia-dev-sindireceita/payment/internal/platform/config"
	"github.com/ia-dev-sindireceita/payment/internal/ports"
)

func writePlatformCert(t *testing.T, notAfter time.Time) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "VERZ"}, NotBefore: notAfter.Add(-48 * time.Hour), NotAfter: notAfter}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kder, _ := x509.MarshalECPrivateKey(key)
	dir := t.TempDir()
	cp, kp := filepath.Join(dir, "c.pem"), filepath.Join(dir, "k.pem")
	if err := os.WriteFile(cp, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(kp, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kder}), 0o600); err != nil {
		t.Fatal(err)
	}
	return cp, kp
}

// Sem o certificado da plataforma o Sicoob não é ligado, e nada quebra.
func TestNewBankRegistrySicoobDesligadoSemCertificado(t *testing.T) {
	reg, err := newBankRegistry(config.Config{}, noopCreds{}, newCertProvider())
	if err != nil {
		t.Fatal(err)
	}
	if reg.Has(ports.BankIDSicoob) {
		t.Fatal("sicoob não deveria estar ligado sem certificado")
	}
	if bankCapabilityReader(reg) != nil {
		t.Fatal("só o stub ligado: a leitura de capacidades deveria ser nil (503)")
	}
}

// Com o certificado, o Sicoob entra no registry com o wrapper de liquidação PIX, o
// invalidador de token e a leitura de capacidades.
func TestNewBankRegistryLigaSicoob(t *testing.T) {
	cfg := config.Config{}
	cfg.Sicoob.ClientCertPath, cfg.Sicoob.ClientKeyPath = writePlatformCert(t, time.Now().Add(24*time.Hour))
	reg, err := newBankRegistry(cfg, noopCreds{}, newCertProvider())
	if err != nil {
		t.Fatal(err)
	}
	set, ok := reg.Get(ports.BankIDSicoob)
	if !ok {
		t.Fatal("sicoob deveria estar ligado")
	}
	if _, ok := set.Bank.(*bank.PixSettlementProvider); !ok || set.Pix == nil || set.CredInvalidator == nil {
		t.Fatalf("provider set incompleto: %+v", set)
	}
	if _, ok := set.Pix.(ports.BankCapabilityReader); !ok {
		t.Fatal("o provider sicoob deveria responder capacidades")
	}
	if bankCapabilityReader(reg) == nil {
		t.Fatal("com o sicoob ligado deveria haver leitura de capacidades")
	}
}

// Certificado configurado mas vencido: o boot falha fechado.
func TestNewBankRegistrySicoobCertificadoVencido(t *testing.T) {
	cfg := config.Config{}
	cfg.Sicoob.ClientCertPath, cfg.Sicoob.ClientKeyPath = writePlatformCert(t, time.Now().Add(-time.Hour))
	if _, err := newBankRegistry(cfg, noopCreds{}, newCertProvider()); err == nil {
		t.Fatal("certificado vencido deveria impedir o boot")
	}
}
