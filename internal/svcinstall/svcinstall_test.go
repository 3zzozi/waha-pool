package svcinstall

import (
	"bytes"
	"encoding/xml"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite the reference files in deploy/")

// referenceSpec renders the reference copies in deploy/.
var referenceSpec = Spec{Binary: "/usr/local/bin/waha", LogFile: "/Users/you/Library/Logs/waha-pool/daemon.log", User: `YOURPC\you`}

func TestDeployCopiesMatchTemplates(t *testing.T) {
	for goos, ref := range map[string]string{
		"linux":   "../../deploy/systemd/waha.service",
		"darwin":  "../../deploy/launchd/io.github.3zzozi.waha.plist",
		"windows": "../../deploy/windows/waha-task.xml",
	} {
		_, got, err := Render(goos, referenceSpec)
		if err != nil {
			t.Fatal(err)
		}
		if *update {
			if err := os.WriteFile(ref, got, 0o644); err != nil { //nolint:gosec // reference file in repo
				t.Fatal(err)
			}
			continue
		}
		want, err := os.ReadFile(ref)
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s is out of date; run: go test ./internal/svcinstall -update", ref)
		}
	}
}

func TestRenderEscapesPathsWithSpaces(t *testing.T) {
	bin := `/Volumes/External Storage/apps/wa"ha&<1>%/waha`
	for _, goos := range []string{"linux", "darwin", "windows"} {
		_, got, err := Render(goos, Spec{Binary: bin, LogFile: "/tmp/x y.log", User: "u"})
		if err != nil {
			t.Fatal(err)
		}
		s := string(got)
		if goos != "linux" {
			dec := xml.NewDecoder(bytes.NewReader(got))
			for {
				_, err := dec.Token()
				if err != nil {
					if err.Error() != "EOF" {
						t.Fatalf("%s: invalid XML: %v", goos, err)
					}
					break
				}
			}
			if strings.Contains(s, "&<1>") {
				t.Fatalf("%s: path not escaped", goos)
			}
		} else if !strings.Contains(s, `ExecStart="/Volumes/External Storage/apps/wa\"ha&<1>%%/waha" daemon`) {
			t.Fatalf("systemd quoting wrong:\n%s", s)
		}
	}
	if _, _, err := Render("linux", Spec{Binary: "waha"}); err == nil {
		t.Fatal("relative binary path must be rejected")
	}
	if _, _, err := Render("plan9", Spec{Binary: "/x"}); err == nil {
		t.Fatal("unsupported OS")
	}
}

func TestInstallAndUninstallCallTheRightTools(t *testing.T) {
	for goos, wantCmds := range map[string][]string{
		"linux":   {"systemctl --user daemon-reload", "systemctl --user enable --now waha.service"},
		"darwin":  {"launchctl bootout", "launchctl bootstrap"},
		"windows": {"schtasks /Create /TN Waha Pool /XML", "schtasks /Run /TN Waha Pool"},
	} {
		home := filepath.Join(t.TempDir(), "home with space")
		var calls []string
		in := &Installer{GOOS: goos, Home: home, Run: func(name string, args ...string) error {
			calls = append(calls, name+" "+strings.Join(args, " "))
			return nil
		}}
		path, err := in.Install(Spec{Binary: "/opt/waha/waha", User: "u"})
		if err != nil {
			t.Fatal(err)
		}
		if fi, err := os.Stat(path); err != nil || (os.PathSeparator == '/' && fi.Mode().Perm() != 0o600) {
			t.Fatalf("%s: service file %v", goos, err)
		}
		for i, w := range wantCmds {
			if i >= len(calls) || !strings.HasPrefix(calls[i], w) {
				t.Fatalf("%s: calls %v, want prefix %q at %d", goos, calls, w, i)
			}
		}
		if goos == "windows" {
			b, _ := os.ReadFile(path)
			if len(b) < 2 || b[0] != 0xFF || b[1] != 0xFE {
				t.Fatal("task XML must be UTF-16LE with BOM")
			}
		}
		calls = nil
		if err := in.Uninstall(); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("%s: service file not removed", goos)
		}
	}
}
