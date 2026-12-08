package docker

import (
	"archive/tar"
	"context"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// cliEngine wraps the Moby client and adds helpers the driver needs beyond the
// stock Engine API.
type cliEngine struct {
	*client.Client
}

func (c cliEngine) ContainerSetLabels(ctx context.Context, name string, labels map[string]string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	in, err := c.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if err != nil {
		return fmt.Errorf("docker: inspect editor labels: %w", err)
	}
	oldID := in.Container.ID
	if oldID == "" {
		return fmt.Errorf("docker: inspect editor: missing container id")
	}
	cfg := in.Container.Config
	host := in.Container.HostConfig
	if cfg == nil || host == nil {
		return fmt.Errorf("docker: inspect editor: missing config")
	}
	merged := map[string]string{}
	for k, v := range cfg.Labels {
		merged[k] = v
	}
	for k, v := range labels {
		merged[k] = v
	}
	// The recreated container starts from the image, so the files copied in
	// before the first start are read out now, before anything is moved,
	// and copied back into the replacement before the old container is removed.
	restore, err := c.keepEditorFiles(ctx, oldID, cfg.Env)
	if err != nil {
		return err
	}
	// Once container state starts changing, complete swap, rollback and cleanup
	// under a bounded detached context so caller cancellation cannot strand
	// a stopped temporary container with active editor labels.
	opCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupLimit)
	defer cancel()
	_, _ = c.ContainerStop(opCtx, oldID, client.ContainerStopOptions{Timeout: intPtr(stopSeconds)})
	prevName := fmt.Sprintf("%s-prev-%d", name, time.Now().UnixNano())
	if _, err := c.ContainerRename(opCtx, oldID, client.ContainerRenameOptions{NewName: prevName}); err != nil {
		rbCtx, rbCancel := context.WithTimeout(context.Background(), cleanupLimit)
		_, startErr := c.ContainerStart(rbCtx, oldID, client.ContainerStartOptions{})
		rbCancel()
		if startErr != nil {
			return fmt.Errorf("docker: rename editor for label: %w (rollback start: %v)", err, startErr)
		}
		return fmt.Errorf("docker: rename editor for label: %w", err)
	}
	cleanupFailed := func(createdID string) error {
		rbCtx, rbCancel := context.WithTimeout(context.Background(), cleanupLimit)
		defer rbCancel()
		if createdID != "" {
			_, _ = c.ContainerRemove(rbCtx, createdID, client.ContainerRemoveOptions{Force: true})
		}
		if _, err := c.ContainerRename(rbCtx, oldID, client.ContainerRenameOptions{NewName: name}); err != nil {
			return fmt.Errorf("rename back: %w", err)
		}
		if _, err := c.ContainerStart(rbCtx, oldID, client.ContainerStartOptions{}); err != nil {
			return fmt.Errorf("restart original: %w", err)
		}
		return nil
	}
	failWithRollback := func(action, createdID string, cause error) error {
		if rbErr := cleanupFailed(createdID); rbErr != nil {
			return fmt.Errorf("docker: %s: %w (rollback: %v)", action, cause, rbErr)
		}
		return fmt.Errorf("docker: %s: %w", action, cause)
	}
	cfgOut := containerConfigFromInspect(cfg, merged)
	opts := client.ContainerCreateOptions{
		Name:       name,
		Config:     cfgOut,
		HostConfig: host,
	}
	created, err := c.ContainerCreate(opCtx, opts)
	if err != nil {
		return failWithRollback("recreate editor", "", err)
	}
	for _, r := range restore {
		if _, err := c.CopyToContainer(opCtx, created.ID, r.opts); err != nil {
			return failWithRollback("restore editor "+r.path, created.ID, err)
		}
	}
	if _, err := c.ContainerStart(opCtx, created.ID, client.ContainerStartOptions{}); err != nil {
		return failWithRollback("start editor after label", created.ID, err)
	}
	rmCtx, rmCancel := context.WithTimeout(context.Background(), cleanupLimit)
	defer rmCancel()
	if _, err := c.ContainerRemove(rmCtx, oldID, client.ContainerRemoveOptions{Force: true}); err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("docker: remove previous editor: %w", err)
	}
	return nil
}

// keptFile is a file read out of an editor, ready to copy back.
type keptFile struct {
	path string
	opts client.CopyToContainerOptions
}

// keepEditorFiles reads the connection token, and the proxy CA bundles when
// the editor's environment points at the upmo bundle, out of the editor. A
// missing token or upmo bundle is an error; a missing system bundle is not.
func (c cliEngine) keepEditorFiles(ctx context.Context, name string, env []string) ([]keptFile, error) {
	now := time.Now().UTC()
	token, err := c.readEditorFile(ctx, name, editorTokenPath)
	if err != nil {
		return nil, err
	}
	tokenTar, err := editorConnTokenTar(string(token), now)
	if err != nil {
		return nil, err
	}
	kept := []keptFile{{editorTokenPath, copyOptions(path.Dir(editorTokenPath), &tokenTar)}}
	if slices.Contains(env, "SSL_CERT_FILE="+proxyCABundlePath) {
		bundle, err := c.readEditorFile(ctx, name, proxyCABundlePath)
		if err != nil {
			return nil, err
		}
		upmo, err := caTar(now, bundle, "etc/", "etc/upmo/", strings.TrimPrefix(proxyCABundlePath, "/"))
		if err != nil {
			return nil, err
		}
		kept = append(kept, keptFile{proxyCABundlePath, rootCopyOptions("/", upmo)})
		// copyProxyCABundle also wrote the system bundle when the image has
		// /etc/ssl/certs; an image without it has nothing to keep.
		const systemBundle = systemBundleDir + "/ca-certificates.crt"
		system, err := c.readEditorFile(ctx, name, systemBundle)
		switch {
		case err == nil:
			sys, err := caTar(now, system, path.Base(systemBundle))
			if err != nil {
				return nil, err
			}
			kept = append(kept, keptFile{systemBundle, rootCopyOptions(systemBundleDir, sys)})
		case !cerrdefs.IsNotFound(err):
			return nil, err
		}
	}
	return kept, nil
}

// readEditorFile copies one regular file of at most MaxFile bytes out of the
// editor. A missing file keeps the engine's not-found error.
func (c cliEngine) readEditorFile(ctx context.Context, name, p string) ([]byte, error) {
	res, err := c.CopyFromContainer(ctx, name, client.CopyFromContainerOptions{SourcePath: p})
	if err != nil {
		return nil, fmt.Errorf("docker: keep editor %s: %w", p, err)
	}
	defer func() { _ = res.Content.Close() }()
	tr := tar.NewReader(res.Content)
	hdr, err := tr.Next()
	if err != nil {
		return nil, fmt.Errorf("docker: keep editor %s: %w", p, err)
	}
	if hdr.Typeflag != tar.TypeReg || hdr.Size > MaxFile {
		return nil, fmt.Errorf("docker: keep editor %s: not a regular file of at most %d bytes", p, MaxFile)
	}
	data, err := io.ReadAll(tr)
	if err != nil {
		return nil, fmt.Errorf("docker: keep editor %s: %w", p, err)
	}
	return data, nil
}

func containerConfigFromInspect(cfg *container.Config, labels map[string]string) *container.Config {
	if cfg == nil {
		return &container.Config{Labels: labels}
	}
	out := *cfg
	out.Labels = labels
	return &out
}

func intPtr(n int) *int { return &n }
