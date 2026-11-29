package secretbox

import (
	"bytes"
	"errors"
	"testing"
)

func TestSealOpenRoundTrip(t *testing.T) {
	box := New([]byte("0123456789abcdef0123456789abcdef"))
	if !box.Configured() {
		t.Fatal("32-byte key left the box unconfigured")
	}
	aad := []byte("aegisflow:test:row-1")
	sealed, err := box.Seal(aad, "top-secret")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(sealed, []byte("top-secret")) || len(sealed) <= 12 {
		t.Fatalf("sealed value is not ciphertext: %x", sealed)
	}
	plain, err := box.Open(aad, sealed)
	if err != nil || plain != "top-secret" {
		t.Fatalf("open = %q err=%v", plain, err)
	}

	// A fresh nonce per write: equal plaintexts never produce equal ciphertexts.
	again, err := box.Seal(aad, "top-secret")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(sealed, again) {
		t.Fatal("two seals of the same value produced the same ciphertext")
	}
}

func TestOpenRejectsWrongAADAndKey(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	box := New(key)
	sealed, err := box.Seal([]byte("row-1"), "secret")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = box.Open([]byte("row-2"), sealed); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("wrong AAD error = %v", err)
	}
	other := New([]byte("ffffffffffffffffffffffffffffffff"))
	if _, err = other.Open([]byte("row-1"), sealed); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("wrong key error = %v", err)
	}
	// Truncated/malformed input is reported without leaking details.
	if _, err = box.Open([]byte("row-1"), sealed[:8]); !errors.Is(err, ErrMalformed) {
		t.Fatalf("short ciphertext error = %v", err)
	}
}

func TestUnconfiguredBox(t *testing.T) {
	for _, box := range []*Box{New(nil), New([]byte("short")), {}} {
		if box.Configured() {
			t.Fatal("unconfigured box reports configured")
		}
		if _, err := box.Seal(nil, "value"); !errors.Is(err, ErrNotConfigured) {
			t.Fatalf("seal error = %v", err)
		}
		if _, err := box.Open(nil, []byte("0123456789abcdef0123456789abcdef")); !errors.Is(err, ErrNotConfigured) {
			t.Fatalf("open error = %v", err)
		}
	}
}
