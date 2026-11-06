package drop

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestGeneratedAlphabet(t *testing.T) {
	if Alphabet != "23456789abcdefghjkmnpqrstuvwxyz" || len(Alphabet) != 31 {
		t.Fatal("alphabet changed")
	}
	seen := map[rune]bool{}
	for _, ch := range Alphabet {
		if seen[ch] || strings.ContainsRune("01ilo", ch) {
			t.Fatal("ambiguous or duplicate symbol")
		}
		seen[ch] = true
	}
}

func TestNameAllocationRetriesAndGrows(t *testing.T) {
	ns := testNamespace(t)
	entropy := append(bytes.Repeat([]byte{0}, 4*16), bytes.Repeat([]byte{1}, 5)...)
	calls := 0
	name, err := ns.Allocate(bytes.NewReader(entropy), func(n Name) bool { calls++; return n == "2222" })
	if err != nil || name != "33333" || calls != 17 {
		t.Fatalf("%q %v calls=%d", name, err, calls)
	}
	// Every four-symbol candidate is occupied, without allocating the full namespace.
	name, err = ns.Allocate(bytes.NewReader(bytes.Repeat([]byte{2}, 4*16+5)), func(n Name) bool { return len(n) == 4 })
	if err != nil || name != "44444" {
		t.Fatalf("%q %v", name, err)
	}
	_, err = ns.Allocate(bytes.NewReader(bytes.Repeat([]byte{0}, 16*72)), func(Name) bool { return true })
	if !errors.Is(err, ErrNamesExhausted) {
		t.Fatalf("exhaustion: %v", err)
	}
	_, err = ns.Allocate(bytes.NewReader(nil), func(Name) bool { return false })
	if !errors.Is(err, io.EOF) {
		t.Fatalf("entropy failure: %v", err)
	}
}

func TestGeneratedNameExclusions(t *testing.T) {
	ns := testNamespace(t)
	raw := []byte{28, 19, 0, 0}
	raw = append(raw, bytes.Repeat([]byte{0}, 4)...)
	n, err := ns.Allocate(bytes.NewReader(raw), func(Name) bool { return false })
	if err != nil || n != "2222" {
		t.Fatalf("xn prefix: %q %v", n, err)
	}
	ns, err = NewNamespace("example.test", []string{"2222"})
	if err != nil {
		t.Fatal(err)
	}
	n, err = ns.Allocate(bytes.NewReader(append(bytes.Repeat([]byte{0}, 4), bytes.Repeat([]byte{1}, 4)...)), func(Name) bool { return false })
	if err != nil || n != "3333" {
		t.Fatalf("reserved: %q %v", n, err)
	}
	// Rejected entropy bytes cannot trap allocation forever.
	_, err = ns.Allocate(bytes.NewReader(bytes.Repeat([]byte{255}, 8192)), func(Name) bool { return false })
	if !errors.Is(err, ErrEntropyExhausted) {
		t.Fatalf("entropy rejection bound: %v", err)
	}
}

func TestCustomNames(t *testing.T) {
	ns := testNamespace(t)
	for _, raw := range []string{"", "Demo", "xn--test", "-x", "x-", strings.Repeat("x", 64), "www", "api", "admin", "mail", "brine", "status", "a.b", "x/y", "é", "x\x00"} {
		if _, err := ns.Custom(raw, func(Name) bool { return false }); err == nil {
			t.Fatalf("accepted %q", raw)
		}
	}
	for _, raw := range []string{"a", "42", "demo-board", "xn-board", strings.Repeat("a", 63)} {
		if n, err := ns.Custom(raw, func(Name) bool { return false }); err != nil || string(n) != raw {
			t.Fatalf("%q %v", n, err)
		}
	}
	if _, err := ns.Custom("used", func(Name) bool { return true }); !errors.Is(err, ErrNameUsed) {
		t.Fatal(err)
	}
}

func testNamespace(t *testing.T) Namespace {
	t.Helper()
	ns, err := NewNamespace("example.test", []string{"status"})
	if err != nil {
		t.Fatal(err)
	}
	return ns
}

func TestNamespaceClassification(t *testing.T) {
	ns := testNamespace(t)
	cases := map[string]HostClass{"example.test": Outside, "EXAMPLE.TEST.": Outside, "a.b.example.test": Outside, "xexample.test": Outside, "127.0.0.1": Outside, "[::1]": Outside, "a.example.test:443": Outside, "a.example.test..": Outside, "brine.example.test": ManagementHost, "BRINE.EXAMPLE.TEST.": ManagementHost, "www.example.test": ReservedHost, "status.example.test": ReservedHost, "demo.example.test": DropHost, "DEMO.EXAMPLE.TEST.": DropHost, "xn--a.example.test": Outside}
	for raw, want := range cases {
		if got, _ := ns.Classify(raw); got != want {
			t.Fatalf("%q: %q != %q", raw, got, want)
		}
	}
	for _, zone := range []string{"", "EXAMPLE.test", "example.test.", "localhost", "127.0.0.1", "::1", "x..test", "xn--x.test"} {
		if _, err := NewNamespace(zone, nil); err == nil {
			t.Fatalf("accepted zone %q", zone)
		}
	}
}

func TestNamespaceFullDNSNameBound(t *testing.T) {
	zone := strings.Repeat("a", 63) + "." + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + "." + strings.Repeat("d", 55)
	ns, err := NewNamespace(zone, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ns.Custom("123456", func(Name) bool { return false }); err == nil {
		t.Fatal("custom host exceeds 253 bytes")
	}
	if class, _ := ns.Classify("123456." + zone); class != Outside {
		t.Fatal("classified an overlong hostname")
	}
	if class, _ := ns.Classify("12345." + zone + "."); class != DropHost {
		t.Fatal("root dot changes exact hostname bound")
	}
	if _, err := ns.Allocate(bytes.NewReader(bytes.Repeat([]byte{0}, 16*(4+5))), func(Name) bool { return true }); !errors.Is(err, ErrNamesExhausted) {
		t.Fatalf("allocator grew beyond DNS limit: %v", err)
	}
	if _, err := NewNamespace(zone+"x", nil); err == nil {
		t.Fatal("management host cannot fit")
	}
}
