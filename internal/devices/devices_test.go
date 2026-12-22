package devices

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func digest(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

func entry(name, key, rest string) string {
	return "[[device]]\nname = " + name + "\nsha256 = \"" + digest(key) + "\"\n" + rest + "\n"
}

func write(t *testing.T, path, text string, modified time.Time) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, modified, modified); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyFollowsTheRegistry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "devices.toml")
	registry := NewRegistry(path)
	if _, known := registry.Verify("Bearer one"); known {
		t.Fatal("a missing registry let a key in")
	}

	start := time.Now().Add(-time.Hour)
	write(t, path, entry(`"ding"`, "one", "admin = true")+"\n"+
		entry(`"\U0001f3b5 guest"`, "two", "admin = false\nservices = [\"home\", \"music\"]")+"\n"+
		entry(`"plain"`, "three", "admin = false"), start)

	owner, known := registry.Verify("Bearer one")
	if !known || owner.Name != "ding" || !owner.Allows("music") {
		t.Fatalf("owner = %+v, %v", owner, known)
	}
	guest, known := registry.Verify("bearer two")
	if !known || guest.Name != "\U0001f3b5 guest" || !guest.Allows("music") || guest.Allows("chat") {
		t.Fatalf("guest = %+v, %v", guest, known)
	}
	if plain, known := registry.Verify("Bearer three"); !known || plain.Allows("music") {
		t.Fatalf("plain = %+v, %v", plain, known)
	}
	for _, header := range []string{"", "one", "Basic one", "Bearer", "Bearer  one", "Bearer one ", "Bearer four"} {
		if _, known := registry.Verify(header); known {
			t.Errorf("%q was let in", header)
		}
	}

	write(t, path, entry(`"ding"`, "four", "admin = true"), start.Add(time.Minute))
	if _, known := registry.Verify("Bearer one"); known {
		t.Fatal("a revoked key still works")
	}
	if names, err := registry.Names(); err != nil || len(names) != 1 || names[0] != "ding" {
		t.Fatalf("names = %v, %v", names, err)
	}

	write(t, path, "[[device]]\nname = ding\n", start.Add(2*time.Minute))
	if _, known := registry.Verify("Bearer four"); known {
		t.Fatal("a broken registry let a key in")
	}
	if _, err := registry.Names(); err == nil {
		t.Fatal("a broken registry listed names")
	}
}

func TestParseRefusesWhatItDoesNotKnow(t *testing.T) {
	good := entry(`"a"`, "one", "admin = false")
	for name, text := range map[string]string{
		"value before a table": "name = \"a\"\n",
		"another table":        good + "[hub]\n",
		"number":               entry(`"a"`, "one", "admin = 1"),
		"missing admin":        entry(`"a"`, "one", ""),
		"blank name":           entry(`" "`, "one", "admin = true"),
		"short digest":         "[[device]]\nname = \"a\"\nsha256 = \"abc\"\nadmin = true\n",
		"same name":            good + entry(`"a"`, "two", "admin = false"),
		"same key":             good + entry(`"b"`, "one", "admin = false"),
		"repeated field":       good + "admin = true\n",
		"repeated service":     entry(`"a"`, "one", "admin = false\nservices = [\"home\", \"home\"]"),
		"bad service":          entry(`"a"`, "one", "admin = false\nservices = [\"Home\"]"),
		"services as text":     entry(`"a"`, "one", "admin = false\nservices = \"home\""),
		"unclosed list":        entry(`"a"`, "one", "admin = false\nservices = [\"home\""),
	} {
		if _, err := parse(text); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if devices, err := parse(strings.Repeat("\n", 3)); err != nil || len(devices) != 0 {
		t.Fatalf("empty registry = %v, %v", devices, err)
	}
}
