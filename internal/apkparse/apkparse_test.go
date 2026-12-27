package apkparse

import (
	"os"
	"testing"
)

// A real APK fixture is optional: drop one at testdata/sample.apk to run this
// against the actual parser. CI uploads are exercised via an injected parser
// stub; live correctness is validated with real APKs on the deployed site.
func TestParseFixture(t *testing.T) {
	const fixture = "../../testdata/sample.apk"
	if _, err := os.Stat(fixture); err != nil {
		t.Skipf("no fixture at %s: %v", fixture, err)
	}
	info, err := Parse(fixture)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if info.Package == "" || info.VersionCode <= 0 || len(info.SHA256) != 64 {
		t.Fatalf("unexpected info: %+v", info)
	}
	t.Logf("parsed: package=%s label=%s version=%s(%d) size=%d icon=%dB",
		info.Package, info.Label, info.VersionName, info.VersionCode, info.SizeBytes, len(info.IconPNG))
}

func TestParseGarbage(t *testing.T) {
	f, err := os.CreateTemp("", "garbage-*.apk")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(f.Name())
	f.WriteString("this is not an apk")
	f.Close()
	if _, err := Parse(f.Name()); err == nil {
		t.Fatal("garbage input should fail")
	}
}
