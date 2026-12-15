package main

import (
	"context"
	"strings"
	"testing"

	"github.com/ia-dev-sindireceita/payment/internal/adapters/secret"
	"github.com/ia-dev-sindireceita/payment/internal/platform/config"
	"github.com/ia-dev-sindireceita/payment/internal/ports"
)

func TestSicoobChannel(t *testing.T) {
	ctx := context.Background()
	creds := secret.NewStore(nil)

	// Sem credencial Sicoob: nada a recadastrar.
	if key, p, err := sicoobChannel(ctx, config.SicoobConfig{}, creds, "t1"); key != "" || p != nil || err != nil {
		t.Fatalf("sem credencial: %q %v %v", key, p, err)
	}

	// Credencial sem chave Pix: ainda nada.
	if err := creds.SetBankCredential(ctx, "t1", ports.BankIDSicoob, "app", ""); err != nil {
		t.Fatal(err)
	}
	if key, _, err := sicoobChannel(ctx, config.SicoobConfig{}, creds, "t1"); key != "" || err != nil {
		t.Fatalf("sem chave: %q %v", key, err)
	}

	// Com chave e sem o Sicoob configurado: recusa, para o mint não cortar o Sicoob.
	if err := creds.SetCreditorKey(ctx, "t1", ports.BankIDSicoob, "1d51764d-9d44-44ef-a0af-aded229a5ee4"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := sicoobChannel(ctx, config.SicoobConfig{}, creds, "t1"); err == nil || !strings.Contains(err.Error(), "PAYMENT_SICOOB_CLIENT_CERT") {
		t.Fatalf("sem config: err = %v", err)
	}

	// Configurado com certificado inexistente: erro de construção, não silêncio.
	bad := config.SicoobConfig{ClientCertPath: "/nao/existe.crt", ClientKeyPath: "/nao/existe.key"}
	if _, _, err := sicoobChannel(ctx, bad, creds, "t1"); err == nil {
		t.Fatal("certificado inexistente devia falhar")
	}
}
