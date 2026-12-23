package vpn

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
)

// The VPN image is built from these two files, which GoProxy carries, so an
// install needs no docker build by hand.
//
//go:embed Dockerfile
var imageDockerfile []byte

//go:embed entrypoint.sh
var imageEntrypoint []byte

// imageHashLabel marks the image with the hash of the files it was built
// from, so a GoProxy with changed files builds it again.
const imageHashLabel = "goproxy.vpn.hash"

// imageBuildTimeout bounds a build; the first one downloads Alpine and its
// packages.
const imageBuildTimeout = 10 * time.Minute

// imageContext returns the docker build context (a tar of the two files) and
// the hash of their contents.
func imageContext(dockerfile, entrypoint []byte) (ctxTar []byte, hash string, err error) {
	h := sha256.New()
	h.Write(dockerfile)
	h.Write([]byte{0})
	h.Write(entrypoint)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, f := range []struct {
		name string
		mode int64
		data []byte
	}{{"Dockerfile", 0o644, dockerfile}, {"entrypoint.sh", 0o755, entrypoint}} {
		hdr := &tar.Header{Name: f.name, Mode: f.mode, Size: int64(len(f.data)), Typeflag: tar.TypeReg}
		if err := tw.WriteHeader(hdr); err != nil {
			return nil, "", err
		}
		if _, err := tw.Write(f.data); err != nil {
			return nil, "", err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), hex.EncodeToString(h.Sum(nil)), nil
}

// ensureImage makes sure the goproxy-vpn image exists and was built from
// GoProxy's current files, and builds it otherwise. It runs outside m.mu (a
// first build takes about a minute); imgMu keeps two syncs from building at
// the same time.
func (m *DockerManager) ensureImage(ctx context.Context) error {
	m.imgMu.Lock()
	defer m.imgMu.Unlock()
	ctxTar, hash, err := imageContext(imageDockerfile, imageEntrypoint)
	if err != nil {
		return fmt.Errorf("could not build the VPN image %s: %w", dockerImage, err)
	}
	out, err := m.dockerExec(ctx, "image", "inspect", "--format", `{{index .Config.Labels "`+imageHashLabel+`"}}`, dockerImage)
	if err == nil && strings.TrimSpace(string(out)) == hash {
		return nil
	}
	m.logger.Printf("vpn-docker: building the %s image (needs the internet; about a minute the first time)", dockerImage)
	bctx, cancel := context.WithTimeout(ctx, imageBuildTimeout)
	defer cancel()
	out, err = m.dockerExecIn(bctx, ctxTar, "build", "-t", dockerImage, "--label", imageHashLabel+"="+hash, "-")
	if err != nil {
		return fmt.Errorf("could not build the VPN image %s: %v%s", dockerImage, err, outputTail(out))
	}
	m.logger.Printf("vpn-docker: built the %s image", dockerImage)
	return nil
}

// outputTail is the end of a docker command's output, for an error message.
func outputTail(out []byte) string {
	s := strings.TrimSpace(string(out))
	if s == "" {
		return ""
	}
	const max = 600
	if len(s) > max {
		s = "…" + s[len(s)-max:]
	}
	return ": " + s
}
