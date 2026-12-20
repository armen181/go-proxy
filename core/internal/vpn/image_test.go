package vpn

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
)

// The image is built from the Dockerfile and entrypoint.sh GoProxy carries:
// the same bytes as in this folder, the script executable.
func TestVPNImageContext(t *testing.T) {
	dockerfile, err := os.ReadFile("Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	entrypoint, err := os.ReadFile("entrypoint.sh")
	if err != nil {
		t.Fatal(err)
	}
	ctxTar, hash, err := imageContext(imageDockerfile, imageEntrypoint)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(bytes.NewReader(ctxTar))
	got := map[string]int64{}
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(tr)
		want := map[string][]byte{"Dockerfile": dockerfile, "entrypoint.sh": entrypoint}[h.Name]
		if want == nil || !bytes.Equal(data, want) {
			t.Fatalf("%s in the build context differs from the file in this folder", h.Name)
		}
		got[h.Name] = h.Mode
	}
	if len(got) != 2 || got["entrypoint.sh"]&0o111 == 0 {
		t.Fatalf("build context files = %v, want Dockerfile and an executable entrypoint.sh", got)
	}
	if len(hash) != 64 {
		t.Fatalf("hash = %q", hash)
	}
	_, again, _ := imageContext(imageDockerfile, imageEntrypoint)
	_, changed, _ := imageContext(imageDockerfile, append([]byte("# changed\n"), imageEntrypoint...))
	if again != hash || changed == hash {
		t.Fatal("the hash must be stable and follow the files")
	}
}

// imageFake answers docker image inspect with label (or "missing") and
// records the build calls.
func imageFake(t *testing.T, m *DockerManager, label string, buildErr error) *[][]string {
	t.Helper()
	var mu sync.Mutex
	var calls [][]string
	base := fakeExecOK(t, nil)
	m.SetExecFn(func(ctx context.Context, args ...string) ([]byte, error) {
		mu.Lock()
		calls = append(calls, append([]string(nil), args...))
		mu.Unlock()
		switch {
		case len(args) > 1 && args[0] == "image" && args[1] == "inspect":
			if label == "missing" {
				return []byte("Error: No such image: goproxy-vpn"), errors.New("exit status 1")
			}
			return []byte(label + "\n"), nil
		case args[0] == "build":
			if buildErr != nil {
				return []byte("step 2/6: RUN apk add\nERROR: unable to fetch alpine packages"), buildErr
			}
			return []byte("built"), nil
		}
		return base(ctx, args...)
	})
	return &calls
}

func countCalls(calls [][]string, first string) int {
	n := 0
	for _, c := range calls {
		if c[0] == first {
			n++
		}
	}
	return n
}

func TestEnsureImageBuildsWhenMissingOrOld(t *testing.T) {
	_, hash, _ := imageContext(imageDockerfile, imageEntrypoint)
	for _, label := range []string{"missing", "", "0123old"} {
		m := NewDockerManager(t.TempDir(), nil)
		calls := imageFake(t, m, label, nil)
		if err := m.ensureImage(context.Background()); err != nil {
			t.Fatalf("label %q: %v", label, err)
		}
		var build []string
		for _, c := range *calls {
			if c[0] == "build" {
				build = c
			}
		}
		want := "build -t goproxy-vpn --label goproxy.vpn.hash=" + hash + " -"
		if strings.Join(build, " ") != want {
			t.Fatalf("label %q: build = %q, want %q", label, strings.Join(build, " "), want)
		}
	}
	// An image built from the current files is kept.
	m := NewDockerManager(t.TempDir(), nil)
	calls := imageFake(t, m, hash, nil)
	if err := m.ensureImage(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := countCalls(*calls, "build"); n != 0 {
		t.Fatalf("current image rebuilt (%d builds)", n)
	}
}

// A failed build shows on the VPN with Docker's last words, and no container
// is started from a missing image.
func TestSyncAccountsImageBuildFails(t *testing.T) {
	m := NewDockerManager(t.TempDir(), nil)
	calls := imageFake(t, m, "missing", errors.New("exit status 1"))
	refs := []VPNAccountRef{{ID: "a1", Name: "A", Enabled: true, VPN: &config.AccountVPNConfig{Enabled: true, OVPN: "client\n"}}}
	if err := m.SyncAccounts(refs); err == nil {
		t.Fatal("SyncAccounts gave no error")
	}
	st := m.List()["a1"]
	if !strings.Contains(st.Error, "could not build the VPN image goproxy-vpn") || !strings.Contains(st.Error, "unable to fetch alpine packages") {
		t.Fatalf("status error = %q", st.Error)
	}
	if n := countCalls(*calls, "run") + countCalls(*calls, "create"); n != 0 {
		t.Fatalf("%d containers started without an image", n)
	}
}
