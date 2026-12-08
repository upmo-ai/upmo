package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/upmo-ai/upmo/internal/runtime"
	"github.com/upmo-ai/upmo/internal/sandboxd/editorgate"
)

const (
	editorNamePrefix = "upmo-editor-"
	labelEditor      = "ai.upmo.editor"
	labelEditorToken = "ai.upmo.editor-tkn" //nolint:gosec // label key name, not a credential
	editorListenPort = 3000
	editorTokenPath  = "/tmp/upmo-editor-token" //nolint:gosec // fixed path to the container token file
)

// StartEditor starts the code editor beside a live sandbox.
func (d *Driver) StartEditor(ctx context.Context, id, status string) (runtime.Endpoint, error) {
	if err := ctx.Err(); err != nil {
		return runtime.Endpoint{}, err
	}
	id, _, ok := d.live(id)
	if !ok {
		return runtime.Endpoint{}, runtime.ErrNotFound
	}
	mountRule, err := runtime.MountRule(status)
	if err != nil {
		return runtime.Endpoint{}, err
	}
	open, err := d.editorOpen(ctx, id)
	if err != nil {
		return runtime.Endpoint{}, err
	}
	if err := runtime.AdmitEditor(open); err != nil {
		if open > 0 {
			if err := d.touchEditor(ctx, id); err != nil {
				return runtime.Endpoint{}, err
			}
			return runtime.Endpoint{URL: editorgate.PublicURL(d.editorBaseURL, id)}, nil
		}
		return runtime.Endpoint{}, err
	}
	image := d.editorImageRef()
	if err := d.ensureImage(ctx, image); err != nil {
		return runtime.Endpoint{}, err
	}
	connToken, err := newEditorConnectionToken()
	if err != nil {
		return runtime.Endpoint{}, err
	}
	proxySecret := make([]byte, 32)
	if _, err := rand.Read(proxySecret); err != nil {
		return runtime.Endpoint{}, err
	}
	defer clear(proxySecret)
	proxyIP, err := d.sandboxdIP(ctx, id)
	if err != nil {
		return runtime.Endpoint{}, err
	}

	port, err := network.ParsePort(fmt.Sprintf("%d/tcp", editorListenPort))
	if err != nil {
		return runtime.Endpoint{}, err
	}
	exposed := network.PortSet{port: struct{}{}}
	labels := map[string]string{
		labelSandbox:               id,
		labelEditor:                "1",
		labelEditorToken:           editorTokenHash(connToken),
		runtime.EditorTouchedLabel: runtime.FormatEditorTouched(d.now()),
	}
	readOnly := mountRule.Mode == runtime.ModeReadOnly
	init := true
	opts := client.ContainerCreateOptions{
		Name: editorContainerName(id),
		Config: &container.Config{
			Image:        image,
			WorkingDir:   ScratchDir,
			ExposedPorts: exposed,
			Labels:       labels,
			Env:          d.proxyEnv(runtime.EditorEgressID(id), proxySecret, proxyIP),
			Cmd: []string{
				"--host", "0.0.0.0",
				"--port", strconv.Itoa(editorListenPort),
				"--connection-token-file", editorTokenPath,
				"--default-folder", ScratchDir,
			},
		},
		NetworkingConfig: &network.NetworkingConfig{
			EndpointsConfig: map[string]*network.EndpointSettings{sandboxNetworkName(id): {}},
		},
		HostConfig: &container.HostConfig{
			CapDrop:       []string{"ALL"},
			CapAdd:        slices.Clone(keepCaps),
			SecurityOpt:   []string{"no-new-privileges:true"},
			RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyDisabled},
			Init:          &init,
			NetworkMode:   container.NetworkMode(sandboxNetworkName(id)),
			Mounts: []mount.Mount{{
				Type:     mount.TypeVolume,
				Source:   volumeName(id),
				Target:   ScratchDir,
				ReadOnly: readOnly,
			}},
		},
	}
	if _, err := d.api.ContainerCreate(ctx, opts); err != nil {
		_ = d.removeEditor(ctx, id)
		return runtime.Endpoint{}, fmt.Errorf("docker: create editor: %w", err)
	}
	tarBuf, err := editorConnTokenTar(connToken, d.now().UTC())
	if err != nil {
		_ = d.removeEditor(ctx, id)
		return runtime.Endpoint{}, fmt.Errorf("docker: editor token file: %w", err)
	}
	if _, err := d.api.CopyToContainer(ctx, editorContainerName(id), copyOptions("/tmp", &tarBuf)); err != nil {
		_ = d.removeEditor(ctx, id)
		return runtime.Endpoint{}, fmt.Errorf("docker: copy editor token: %w", err)
	}
	if err := d.copyProxyCABundle(ctx, editorContainerName(id)); err != nil {
		_ = d.removeEditor(ctx, id)
		return runtime.Endpoint{}, err
	}
	if _, err := d.api.ContainerStart(ctx, editorContainerName(id), client.ContainerStartOptions{}); err != nil {
		_ = d.removeEditor(ctx, id)
		return runtime.Endpoint{}, fmt.Errorf("docker: start editor: %w", err)
	}
	res, err := d.api.ContainerInspect(ctx, editorContainerName(id), client.ContainerInspectOptions{})
	if err != nil {
		_ = d.removeEditor(ctx, id)
		return runtime.Endpoint{}, fmt.Errorf("docker: inspect editor: %w", err)
	}
	ip, err := editorNetworkIP(res, sandboxNetworkName(id))
	if err != nil {
		_ = d.removeEditor(ctx, id)
		return runtime.Endpoint{}, err
	}
	ctxLease, cancelLease := context.WithCancel(context.Background())
	d.mu.Lock()
	if b, ok := d.boxes[id]; ok {
		b.nextLease++
		if b.nextLease == 0 {
			b.nextLease++
		}
		b.editorIP = netip.MustParseAddr(ip)
		b.editorSecret = sha256.Sum256(proxySecret)
		b.editorLease = b.nextLease
		b.editorConnToken = connToken
		b.editorCtx = ctxLease
		b.editorCancel = cancelLease
		d.boxes[id] = b
	} else {
		cancelLease()
	}
	d.mu.Unlock()
	return runtime.Endpoint{URL: editorgate.PublicURL(d.editorBaseURL, id)}, nil
}

// StopEditor stops and removes the editor beside the sandbox, if any.
func (d *Driver) StopEditor(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	id = strings.TrimSpace(id)
	revokeErr := d.revoke(runtime.EditorEgressID(id), "stop_editor")
	if err := d.removeEditor(ctx, id); err != nil {
		return err
	}
	d.mu.Lock()
	if b, ok := d.boxes[id]; ok {
		b.editorConnToken = ""
		d.boxes[id] = b
	}
	d.mu.Unlock()
	return revokeErr
}

func (d *Driver) sandboxdIP(ctx context.Context, id string) (string, error) {
	d.mu.Lock()
	b, ok := d.boxes[id]
	d.mu.Unlock()
	if !ok {
		return "", runtime.ErrNotFound
	}
	hostname, _ := os.Hostname()
	res, err := d.api.ContainerInspect(ctx, strings.TrimSpace(hostname), client.ContainerInspectOptions{})
	if err != nil {
		return "", fmt.Errorf("docker: inspect sandboxd: %w", err)
	}
	return sandboxNetworkIP(res, b.network)
}

func (d *Driver) editorOpen(ctx context.Context, sandboxID string) (int, error) {
	list, err := d.api.ContainerList(ctx, client.ContainerListOptions{
		Filters: client.Filters{}.
			Add("label", labelEditor+"=1").
			Add("label", labelSandbox+"="+sandboxID),
	})
	if err != nil {
		return 0, fmt.Errorf("docker: list editors: %w", err)
	}
	n := 0
	for _, c := range list.Items {
		if c.State == container.StateRunning {
			n++
		}
	}
	return n, nil
}

func (d *Driver) removeEditor(ctx context.Context, sandboxID string) error {
	_, err := d.api.ContainerRemove(ctx, editorContainerName(sandboxID), client.ContainerRemoveOptions{Force: true})
	if err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("docker: remove editor: %w", err)
	}
	return nil
}

func editorContainerName(id string) string { return editorNamePrefix + id }

// lockEditorTouch serializes recreate/relabel operations for the same sandbox
// so concurrent requests cannot race on the editor container name.
func (d *Driver) lockEditorTouch(sandboxID string) func() {
	d.mu.Lock()
	if d.editorTouchMu == nil {
		d.editorTouchMu = map[string]*sync.Mutex{}
	}
	m, ok := d.editorTouchMu[sandboxID]
	if !ok {
		m = &sync.Mutex{}
		d.editorTouchMu[sandboxID] = m
	}
	d.mu.Unlock()
	m.Lock()
	return m.Unlock
}

// touchEditor relabels the editor, which recreates its container, and then
// records the address the new container got, so Authenticate keeps matching
// the editor's proxy requests.
func (d *Driver) touchEditor(ctx context.Context, sandboxID string) error {
	unlock := d.lockEditorTouch(sandboxID)
	defer unlock()
	name := editorContainerName(sandboxID)
	if err := d.api.ContainerSetLabels(ctx, name, map[string]string{
		runtime.EditorTouchedLabel: runtime.FormatEditorTouched(d.now()),
	}); err != nil {
		return err
	}
	res, err := d.api.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if err != nil {
		return fmt.Errorf("docker: inspect editor: %w", err)
	}
	ip, err := editorNetworkIP(res, sandboxNetworkName(sandboxID))
	if err != nil {
		return err
	}
	d.mu.Lock()
	if b, ok := d.boxes[sandboxID]; ok {
		b.editorIP = netip.MustParseAddr(ip)
		d.boxes[sandboxID] = b
	}
	d.mu.Unlock()
	return nil
}

// TouchEditor updates the editor idle-touch label.
func (d *Driver) TouchEditor(ctx context.Context, sandboxID string) error {
	return d.touchEditor(ctx, sandboxID)
}

func (d *Driver) sweepIdleEditors(ctx context.Context) (int, error) {
	list, err := d.api.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: client.Filters{}.Add("label", labelEditor+"=1"),
	})
	if err != nil {
		return 0, fmt.Errorf("docker: list editors: %w", err)
	}
	now := d.now().UTC()
	removed := 0
	var errs []error
	for _, c := range list.Items {
		if c.Labels[labelEditor] != "1" {
			continue
		}
		stop, err := runtime.StopIdleEditor(c.Labels[runtime.EditorTouchedLabel], now)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !stop {
			continue
		}
		sandboxID := strings.TrimSpace(c.Labels[labelSandbox])
		if sandboxID == "" {
			for _, raw := range c.Names {
				name := strings.TrimPrefix(raw, "/")
				if id, ok := strings.CutPrefix(name, editorNamePrefix); ok {
					sandboxID = id
					break
				}
			}
		}
		if revokeErr := d.revoke(runtime.EditorEgressID(sandboxID), "sweep_editor"); revokeErr != nil {
			errs = append(errs, revokeErr)
		}
		if err := d.removeEditor(ctx, sandboxID); err != nil {
			errs = append(errs, err)
			continue
		}
		d.mu.Lock()
		if b, ok := d.boxes[sandboxID]; ok {
			b.editorConnToken = ""
			d.boxes[sandboxID] = b
		}
		d.mu.Unlock()
		removed++
	}
	return removed, errors.Join(errs...)
}

func editorTokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func editorConnTokenTar(token string, now time.Time) (bytes.Buffer, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	data := []byte(token)
	if err := tw.WriteHeader(&tar.Header{
		Typeflag: tar.TypeReg,
		Name:     "upmo-editor-token",
		Mode:     0o444,
		Size:     int64(len(data)),
		ModTime:  now,
	}); err != nil {
		return buf, err
	}
	if _, err := tw.Write(data); err != nil {
		return buf, err
	}
	if err := tw.Close(); err != nil {
		return buf, err
	}
	return buf, nil
}

func newEditorConnectionToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return strings.ToUpper(hex.EncodeToString(b)), nil
}
