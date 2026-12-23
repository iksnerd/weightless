package hub

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
)

func sample() Revision {
	return Revision{
		Publisher:  "acme",
		Repo:       "tiny-model",
		Type:       "model",
		InfoHash:   strings.Repeat("ab", 32),
		V1InfoHash: strings.Repeat("cd", 20),
		Message:    "first",
		CreatedAt:  1700000000,
	}
}

// The signed bytes are a wire contract: spelled out here by hand so a change in
// encoding (which would invalidate every published signature) fails loudly.
func TestSigningInputIsCanonical(t *testing.T) {
	pub := ed25519.PublicKey(strings.Repeat("K", 32))
	got, err := sample().SigningInput(pub)
	if err != nil {
		t.Fatal(err)
	}
	want := "weightless:revision:v1" +
		"d3:alg7:ed25519" +
		"10:created_ati1700000000e" +
		"9:info_hash32:" + strings.Repeat("\xab", 32) +
		"7:message5:first" +
		"6:parent0:" +
		"3:pub32:" + strings.Repeat("K", 32) +
		"9:publisher4:acme" +
		"4:repo10:tiny-model" +
		"4:type5:model" +
		"1:vi1e" +
		"12:v1_info_hash20:" + strings.Repeat("\xcd", 20) +
		"e" // byte-wise key order: "v" sorts before "v1_info_hash"
	if string(got) != want {
		t.Fatalf("signing input\n got %q\nwant %q", got, want)
	}
}

func TestSignVerifyAndTamper(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(nil)
	r := sample()
	if err := r.Sign(priv); err != nil {
		t.Fatal(err)
	}
	if err := r.Verify(pub); err != nil {
		t.Fatalf("valid signature rejected: %v", err)
	}
	input, _ := r.SigningInput(pub)
	sum := sha256.Sum256(input)
	if r.ID != hex.EncodeToString(sum[:]) {
		t.Errorf("ID = %s, want SHA-256 of the signing input", r.ID)
	}

	mutations := map[string]func(*Revision){
		"publisher":  func(r *Revision) { r.Publisher = "evil" },
		"repo":       func(r *Revision) { r.Repo = "other" },
		"type":       func(r *Revision) { r.Type = "dataset" },
		"parent":     func(r *Revision) { r.Parent = strings.Repeat("0", 64) },
		"info_hash":  func(r *Revision) { r.InfoHash = strings.Repeat("00", 32) },
		"v1":         func(r *Revision) { r.V1InfoHash = strings.Repeat("00", 20) },
		"message":    func(r *Revision) { r.Message = "changed" },
		"created_at": func(r *Revision) { r.CreatedAt++ },
		"id":         func(r *Revision) { r.ID = strings.Repeat("0", 64) },
		"signature":  func(r *Revision) { r.Signature = strings.Repeat("0", 128) },
	}
	for name, mutate := range mutations {
		c := r
		mutate(&c)
		if c.Verify(pub) == nil {
			t.Errorf("tampered %s verified", name)
		}
	}
	other, _, _ := ed25519.GenerateKey(nil)
	if r.Verify(other) == nil {
		t.Error("verified under the wrong key")
	}
}

func TestNameGrammar(t *testing.T) {
	for _, ok := range []string{"ab", "a-b", "0llama", strings.Repeat("a", 39)} {
		if !ValidName(ok) {
			t.Errorf("ValidName(%q) = false", ok)
		}
	}
	for _, bad := range []string{"", "a", "-ab", "Ab", "a_b", "a.b", "a/b", "..", "ab\n", strings.Repeat("a", 40)} {
		if ValidName(bad) {
			t.Errorf("ValidName(%q) = true", bad)
		}
	}
}

func TestParseRef(t *testing.T) {
	id := strings.Repeat("a", 64)
	p, r, rev, err := ParseRef("acme/tiny@" + id)
	if err != nil || p != "acme" || r != "tiny" || rev != id {
		t.Fatalf("got %q %q %q %v", p, r, rev, err)
	}
	if _, _, rev, err = ParseRef("acme/tiny"); err != nil || rev != "" {
		t.Fatalf("got %q %v", rev, err)
	}
	for _, bad := range []string{"acme", "acme/", "/tiny", "acme/tiny/x", "../tiny", "acme/tiny@", "acme/tiny@abc", "acme/tiny@" + strings.Repeat("A", 64)} {
		if _, _, _, err := ParseRef(bad); err == nil {
			t.Errorf("ParseRef(%q) accepted", bad)
		}
	}
}

func TestSigningRejectsUnrecognizedFields(t *testing.T) {
	_, priv, _ := ed25519.GenerateKey(nil)
	for name, mutate := range map[string]func(*Revision){
		"escape in message": func(r *Revision) { r.Message = "\x1b[2Jhi" },
		"huge message":      func(r *Revision) { r.Message = strings.Repeat("x", MaxMessageLen+1) },
		"invalid utf8":      func(r *Revision) { r.Message = "\xff" },
		"type":              func(r *Revision) { r.Type = "space" },
		"upper hash":        func(r *Revision) { r.InfoHash = strings.Repeat("AB", 32) },
		"no time":           func(r *Revision) { r.CreatedAt = 0 },
		"repo":              func(r *Revision) { r.Repo = "../x" },
	} {
		r := sample()
		mutate(&r)
		if r.Sign(priv) == nil {
			t.Errorf("%s: signed", name)
		}
	}
}

func TestRepoNameGrammar(t *testing.T) {
	for _, ok := range []string{"ab", "llama-3.1-8b", "my_set", "a.", strings.Repeat("a", 96)} {
		if !ValidRepoName(ok) {
			t.Errorf("ValidRepoName(%q) = false", ok)
		}
	}
	for _, bad := range []string{"", "a", ".a", "_a", "-a", "a..b", "A", "a/b", "a b", "ab\n", strings.Repeat("a", 97)} {
		if ValidRepoName(bad) {
			t.Errorf("ValidRepoName(%q) = true", bad)
		}
	}
	if _, repo, _, err := ParseRef("acme/llama-3.1-8b"); err != nil || repo != "llama-3.1-8b" {
		t.Errorf("ParseRef: %q %v", repo, err)
	}
	if _, _, _, err := ParseRef("ac.me/tiny"); err == nil {
		t.Error("publisher grammar widened")
	}
}
