package recovery

import (
	"bytes"
	"encoding/hex"
	"errors"
	"testing"
)

func unhex(t *testing.T, value string) []byte {
	t.Helper()
	data, err := hex.DecodeString(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestRFC9180AuthVector(t *testing.T) {
	// RFC 9180 A.1.3 and A.1.3.1. Mode 2, suite 0x0020/0x0001/0x0001.
	kem, kdf, aead := suite.Params()
	if kem != 0x0020 || kdf != 0x0001 || aead != 0x0001 {
		t.Fatal("unexpected HPKE suite")
	}
	seed := unhex(t, "6e6d8f200ea2fb20c30b003a8b4f433d2f4ed4c2658d5bc8ce2fef718059c9f7")
	info := unhex(t, "4f6465206f6e2061204772656369616e2055726e")
	aad := unhex(t, "436f756e742d30")
	plaintext := unhex(t, "4265617574792069732074727574682c20747275746820626561757479")
	encWant := unhex(t, "23fb952571a14a25e3d678140cd0e5eb47a0961bb18afcf85896e5453c312e76")
	cipherWant := unhex(t, "5fd92cc9d46dbf8943e72a07e42f363ed5f721212cd90bcfd072bfd9f44e06b80fd17824947496e21b680c141b")
	skS, err := ImportPrivateKey(unhex(t, "dc4a146313cce60a278a5323d321f051c5707e9c45ba21a3479fecdf76fc69dd"))
	if err != nil {
		t.Fatal(err)
	}
	skR, err := ImportPrivateKey(unhex(t, "fdea67cf831f1ca98d8e27b1f6abeb5b7745e9d35348b80fa407ff6958f9137e"))
	if err != nil {
		t.Fatal(err)
	}
	pkS, err := publicKey(unhex(t, "8b0c70873dc5aecb7f9ee4e62406a397b350e57012be45cf53b7105ae731790b"))
	if err != nil {
		t.Fatal(err)
	}
	pkR, err := publicKey(unhex(t, "1632d5c2f71c2b38d0a8fcc359355200caa8b1ffdf28618080466c909cb69b2e"))
	if err != nil {
		t.Fatal(err)
	}
	enc, ct, err := sealAuth(bytes.NewReader(seed), skS.key, pkR, info, aad, plaintext)
	if err != nil || !bytes.Equal(enc, encWant) || !bytes.Equal(ct, cipherWant) {
		t.Fatalf("RFC Auth encapsulation or ciphertext mismatch: %v", err)
	}
	got, err := openAuth(skR.key, pkS, info, aad, encWant, cipherWant)
	if err != nil || !bytes.Equal(got, plaintext) {
		t.Fatalf("opening published RFC ciphertext failed: %v", err)
	}

	// Unlike the production one-shot envelope, the RFC encryptions share one
	// sender context and one recipient context across all published records.
	sender, err := suite.NewSender(pkR, info)
	if err != nil {
		t.Fatal(err)
	}
	enc, sealer, err := sender.SetupAuth(bytes.NewReader(seed), skS.key)
	if err != nil || !bytes.Equal(enc, encWant) {
		t.Fatalf("shared context encapsulation mismatch: %v", err)
	}
	receiver, err := suite.NewReceiver(skR.key, info)
	if err != nil {
		t.Fatal(err)
	}
	opener, err := receiver.SetupAuth(encWant, pkS)
	if err != nil {
		t.Fatal(err)
	}

	checkpoints := []struct {
		sequence int
		aad      string
		ct       []byte
	}{
		{0, "436f756e742d30", cipherWant},
		{1, "436f756e742d31", unhex(t, "d3736bb256c19bfa93d79e8f80b7971262cb7c887e35c26370cfed62254369a1b52e3d505b79dd699f002bc8ed")},
		{2, "436f756e742d32", unhex(t, "122175cfd5678e04894e4ff8789e85dd381df48dcaf970d52057df2c9acc3b121313a2bfeaa986050f82d93645")},
		{4, "436f756e742d34", unhex(t, "dae12318660cf963c7bcbef0f39d64de3bf178cf9e585e756654043cc5059873bc8af190b72afc43d1e0135ada")},
		{255, "436f756e742d323535", unhex(t, "55d53d85fe4d9e1e97903101eab0b4865ef20cef28765a47f840ff99625b7d69dee927df1defa66a036fc58ff2")},
		{256, "436f756e742d323536", unhex(t, "42fa248a0e67ccca688f2b1d13ba4ba84755acf764bd797c8f7ba3b9b1dc3330326f8d172fef6003c79ec72319")},
	}
	next := 0
	for _, checkpoint := range checkpoints {
		aad := unhex(t, checkpoint.aad)
		if next < checkpoint.sequence {
			if got, err := opener.Open(checkpoint.ct, aad); err == nil || len(got) != 0 {
				t.Fatalf("opened sequence %d while expecting %d", checkpoint.sequence, next)
			}
		}
		// The RFC does not publish bytes for these intermediate positions.
		// These records only advance both counters; they are never used as
		// expected ciphertext for the published checkpoints.
		for ; next < checkpoint.sequence; next++ {
			filler := []byte("unpublished sequence")
			intermediate, err := sealer.Seal(filler, nil)
			if err != nil {
				t.Fatalf("advance sender at %d: %v", next, err)
			}
			if got, err := opener.Open(intermediate, nil); err != nil || !bytes.Equal(got, filler) {
				t.Fatalf("advance receiver at %d: %v", next, err)
			}
		}
		ct, err := sealer.Seal(plaintext, aad)
		if err != nil || !bytes.Equal(ct, checkpoint.ct) {
			t.Fatalf("published ciphertext mismatch at sequence %d: %v", checkpoint.sequence, err)
		}
		wrongAAD := bytes.Clone(aad)
		wrongAAD[0] ^= 1
		if got, err := opener.Open(checkpoint.ct, wrongAAD); err == nil || len(got) != 0 {
			t.Fatalf("sequence %d accepted incorrect AAD", checkpoint.sequence)
		}
		if got, err := opener.Open(checkpoint.ct, aad); err != nil || !bytes.Equal(got, plaintext) {
			t.Fatalf("open published sequence %d: %v", checkpoint.sequence, err)
		}
		next++
	}

	tampered := bytes.Clone(cipherWant)
	tampered[0] ^= 1
	for _, test := range []struct {
		name                  string
		wrongSender           bool
		info, aad, ciphertext []byte
	}{
		{"sender", true, info, aad, cipherWant},
		{"info", false, []byte("wrong info"), aad, cipherWant},
		{"AAD", false, info, []byte("wrong AAD"), cipherWant},
		{"ciphertext", false, info, aad, tampered},
	} {
		t.Run(test.name, func(t *testing.T) {
			key := pkS
			if test.wrongSender {
				key = pkR
			}
			got, err := openAuth(skR.key, key, test.info, test.aad, encWant, test.ciphertext)
			if got != nil || !errors.Is(err, ErrEnvelope) {
				t.Fatal("tampered RFC inputs were accepted")
			}
		})
	}
}
