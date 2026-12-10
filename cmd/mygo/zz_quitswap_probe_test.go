package main

// A scratch probe for PR #2112 (not committed): a real update of an app that
// runs App.Run, installed as it quits through Relaunch, Quit or SIGTERM, and
// started through Launch Services on macOS.

import (
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/internal/update"
)

const probeMain = `package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/egoist/mygo"
)

const marker = %q

func logf(format string, a ...any) {
	f, err := os.OpenFile(marker, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	fmt.Fprintf(f, format+"\n", a...)
	f.Close()
}

func main() {
	v := mygo.App.Version()
	exe, _ := os.Executable()
	logf("start %%s %%d %%s", v, os.Getpid(), exe)
	mode, _ := os.ReadFile(marker + ".mode")
	mygo.App.WhenReady(func() {
		if v != "1.0.0" {
			logf("ready %%s", v)
			go func() { time.Sleep(500 * time.Millisecond); mygo.App.Quit() }()
			return
		}
		go func() {
			ctx := context.Background()
			up, err := mygo.Updater.Check(ctx)
			if err != nil || up == nil {
				logf("check %%v %%v", up, err)
				mygo.App.Quit()
				return
			}
			err = up.Install(ctx, nil)
			logf("installed %%s %%v", up.Version, err)
			switch strings.TrimSpace(string(mode)) {
			case "relaunch":
				mygo.App.Relaunch()
			case "quit":
				mygo.App.Quit()
			case "sigterm":
				p, _ := os.FindProcess(os.Getpid())
				p.Signal(sigterm)
			}
		}()
	})
	if err := mygo.App.Run(); err != nil {
		logf("run error %%v", err)
	}
	logf("exit %%s %%d", v, os.Getpid())
}
`

func TestQuitSwapProbe(t *testing.T) {
	work := t.TempDir()
	marker := filepath.Join(work, "marker.log")
	files := map[string]string{"main.go": fmt.Sprintf(probeMain, marker)}
	if runtime.GOOS == "windows" {
		files["sig.go"] = "package main\n\nimport \"os\"\n\nvar sigterm = os.Interrupt\n"
	} else {
		files["sig.go"] = "package main\n\nimport \"syscall\"\n\nvar sigterm = syscall.SIGTERM\n"
	}
	dir := testModule(t, files)
	pub, priv, _ := ed25519.GenerateKey(nil)
	t.Setenv("MYGO_UPDATER_PRIVATE_KEY", base64.StdEncoding.EncodeToString(priv))
	serve := t.TempDir()
	srv := httptest.NewServer(http.FileServer(http.Dir(serve)))
	defer srv.Close()
	goos, goarch := runtime.GOOS, runtime.GOARCH
	target := goos + "-" + goarch
	build := func(version, out string) string {
		c, err := loadConfig(dir)
		if err != nil {
			t.Fatal(err)
		}
		c.Name, c.Version, c.Out = "Quit Swap Probe", version, out
		c.Updates = &Updates{PublicKey: base64.StdEncoding.EncodeToString(pub), URL: srv.URL, TagPrefix: "v"}
		opts := buildOptions{sign: "-", skipDMG: true, work: t.TempDir()}
		if opts.pkg, err = packageDir(c); err != nil {
			t.Fatal(err)
		}
		if _, err := buildPlatform(c, goos, goarch, opts); err != nil {
			t.Fatal(err)
		}
		return filepath.Join(dir, out, target)
	}
	v1 := build("1.0.0", "dist1")
	v2 := build("1.1.0", "dist2")
	for _, d := range []string{v2} {
		entries, _ := os.ReadDir(d)
		for _, e := range entries {
			if n := e.Name(); strings.HasSuffix(n, ".tar.gz") || strings.HasSuffix(n, ".json") || strings.HasSuffix(n, ".delta") || strings.HasSuffix(n, ".zip") {
				b, _ := os.ReadFile(filepath.Join(d, n))
				os.WriteFile(filepath.Join(serve, n), b, 0o644)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(serve, update.ManifestName(target))); err != nil {
		t.Fatal(err)
	}
	modes := []string{"relaunch", "quit", "sigterm"}
	if goos == "windows" {
		modes = []string{"relaunch", "quit"}
	}
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			os.Remove(marker)
			os.WriteFile(marker+".mode", []byte(mode), 0o644)
			install := t.TempDir()
			var exe, app string
			switch goos {
			case "darwin":
				app = filepath.Join(install, "Quit Swap Probe.app")
				if out, err := exec.Command("ditto", filepath.Join(v1, "Quit Swap Probe.app"), app).CombinedOutput(); err != nil {
					t.Fatal(err, string(out))
				}
			default:
				entries, _ := os.ReadDir(v1)
				for _, e := range entries {
					if n := e.Name(); strings.HasSuffix(n, ".tar.gz") || strings.HasSuffix(n, ".json") || strings.HasSuffix(n, ".delta") || strings.HasSuffix(n, ".zip") {
						continue
					}
					if err := copyResource(filepath.Join(v1, e.Name()), filepath.Join(install, e.Name())); err != nil {
						t.Fatal(err)
					}
				}
				entries, _ = os.ReadDir(install)
				for _, e := range entries {
					t.Logf("installed file %s", e.Name())
				}
				exe = filepath.Join(install, "quit-swap-probe")
				if goos == "windows" {
					exe = filepath.Join(install, "Quit Swap Probe.exe")
				}
			}
			start := func() {
				var cmd *exec.Cmd
				if goos == "darwin" {
					cmd = exec.Command("open", app)
				} else {
					cmd = exec.Command(exe)
				}
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				go cmd.Wait()
			}
			start()
			want := "ready 1.1.0"
			if mode != "relaunch" {
				want = "exit 1.0.0"
			}
			waitFor := func(want string) string {
				deadline := time.Now().Add(90 * time.Second)
				for time.Now().Before(deadline) {
					b, _ := os.ReadFile(marker)
					if strings.Contains(string(b), want) {
						return string(b)
					}
					time.Sleep(200 * time.Millisecond)
				}
				b, _ := os.ReadFile(marker)
				t.Fatalf("no %q in the marker:\n%s\n%s", want, b, updateLog(t))
				return ""
			}
			log := waitFor(want)
			if mode != "relaunch" {
				// The swap runs after the exit: wait for it, then start the
				// app again and see which version runs.
				time.Sleep(5 * time.Second)
				start()
				log = waitFor("ready 1.1.0")
			}
			time.Sleep(2 * time.Second)
			b, _ := os.ReadFile(marker)
			log = string(b)
			t.Logf("marker:\n%s", log)
			t.Logf("update.log:\n%s", updateLog(t))
			if n := strings.Count(log, "start 1.1.0"); n != 1 {
				t.Errorf("1.1.0 started %d times", n)
			}
			if goos == "darwin" {
				leftovers, _ := filepath.Glob(filepath.Join(install, ".*"))
				all, _ := os.ReadDir(install)
				for _, e := range all {
					t.Logf("in the install folder: %s", e.Name())
				}
				if len(leftovers) != 0 {
					t.Errorf("left behind: %v", leftovers)
				}
				if out, _ := exec.Command("pgrep", "-fl", "once process|Quit Swap Probe").CombinedOutput(); len(out) > 0 {
					t.Logf("processes still running: %s", out)
				}
			}
		})
	}
}

func updateLog(t *testing.T) string {
	home, _ := os.UserHomeDir()
	var paths []string
	switch runtime.GOOS {
	case "darwin":
		paths = []string{filepath.Join(home, "Library", "Logs", "Quit Swap Probe", "update.log")}
	}
	var s string
	for _, p := range paths {
		b, _ := os.ReadFile(p)
		s += string(b)
	}
	return s
}
