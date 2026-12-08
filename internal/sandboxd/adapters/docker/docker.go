// Package docker is the local Docker Engine driver for the container tier.
// It talks to the engine named by DOCKER_HOST, or the default
// socket, through the official Engine API client.
//
// Every sandbox is one container with all capabilities dropped but a small
// set, no-new-privileges, the engine's default seccomp and AppArmor profiles,
// docker-init as PID 1 and the fixed resource shape. Its private
// scratch volume is mounted at /scratch. No host path and no engine socket is
// ever mounted into a sandbox. User namespaces are a daemon setting
// (userns-remap or rootless Docker); the driver reports them but cannot turn
// them on per container.
//
// Every sandbox joins one internal bridge network (Options.Network), which
// has no route off the bridge and no outside DNS. The only thing a sandbox
// can reach there is the sandboxd egress proxy, which is attached to the
// same network; HTTP_PROXY, HTTPS_PROXY and ALL_PROXY point at it with the
// sandbox id as the proxy user name. With an https proxy URL, sandboxd joins
// each sandbox network under the proxy host name, so the sandbox verifies
// the proxy certificate against that name, and the CA bundle is copied in
// before the sandbox starts. The driver creates the network when it is
// missing and refuses one that is not internal.
//
// Commands run under the image's timeout program, so an image must ship
// coreutils or busybox timeout and a sleep that accepts infinity.
package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/upmo-ai/upmo/internal/platform/tlscheck"
	"github.com/upmo-ai/upmo/internal/runtime"
	"github.com/upmo-ai/upmo/internal/sandboxd/editorgate"
	"github.com/upmo-ai/upmo/internal/sandboxd/egress"
)

const (
	// ScratchDir is where the scratch volume is mounted, and where a
	// relative path or a command with no directory starts.
	ScratchDir = "/scratch"
	// DefaultMemory is the memory limit of a sandbox. The runtime sets none, so
	// the driver bounds it to keep one sandbox from starving the host.
	DefaultMemory int64 = 2 << 30
	// DefaultNetwork is the internal bridge every sandbox joins.
	DefaultNetwork = "upmo-sandbox-egress"
	// DefaultProxyURL is where a sandbox finds the egress proxy when nothing
	// else is set: sandboxd on the engine host. Compose sets the sandboxd
	// service on the sandbox network instead, because an internal network
	// cannot reach the engine host.
	DefaultProxyURL = "http://host.docker.internal:3128"
	// DefaultEditorImage is the code editor when Options.EditorImage and
	// UPMO_EDITOR_IMAGE are empty. Override to use an install-built image.
	DefaultEditorImage = "gitpod/openvscode-server:1.92.1@sha256:3b837807c9fdfec8b577e0e58c6acf093ce27b6bdb33e2b468d864ee66861fe8"

	namePrefix = "upmo-sandbox-"

	labelSandbox = "ai.upmo.sandbox"
	labelTask    = "ai.upmo.task"
	labelTier    = "ai.upmo.tier"
	labelExpires = "ai.upmo.expires"
	labelNetwork = "ai.upmo.sandbox-network"

	pingTimeout  = 5 * time.Second
	stopSeconds  = 5
	cleanupLimit = 30 * time.Second
)

// keepCaps are the capabilities a sandbox keeps after dropping all: enough
// for a package manager and file ownership, without raw sockets, mknod or
// chroot.
var keepCaps = []string{"CHOWN", "DAC_OVERRIDE", "FOWNER", "FSETID", "KILL", "SETGID", "SETUID", "NET_BIND_SERVICE"}

// ErrPaused reports a command sent to a paused sandbox. Its files can still
// be read and written. It is the port's error, so the HTTP routes can name
// it without importing this driver.
var ErrPaused = runtime.ErrPaused

// engine is the part of the Engine API client the driver uses.
type engine interface {
	ImageInspect(ctx context.Context, image string, opts ...client.ImageInspectOption) (client.ImageInspectResult, error)
	ImagePull(ctx context.Context, ref string, opts client.ImagePullOptions) (client.ImagePullResponse, error)
	ContainerCreate(ctx context.Context, opts client.ContainerCreateOptions) (client.ContainerCreateResult, error)
	ContainerStart(ctx context.Context, id string, opts client.ContainerStartOptions) (client.ContainerStartResult, error)
	ContainerStop(ctx context.Context, id string, opts client.ContainerStopOptions) (client.ContainerStopResult, error)
	ContainerRemove(ctx context.Context, id string, opts client.ContainerRemoveOptions) (client.ContainerRemoveResult, error)
	ContainerList(ctx context.Context, opts client.ContainerListOptions) (client.ContainerListResult, error)
	ContainerInspect(ctx context.Context, id string, opts client.ContainerInspectOptions) (client.ContainerInspectResult, error)
	ContainerSetLabels(ctx context.Context, name string, labels map[string]string) error
	VolumeRemove(ctx context.Context, id string, opts client.VolumeRemoveOptions) (client.VolumeRemoveResult, error)
	NetworkInspect(ctx context.Context, id string, opts client.NetworkInspectOptions) (client.NetworkInspectResult, error)
	NetworkCreate(ctx context.Context, name string, opts client.NetworkCreateOptions) (client.NetworkCreateResult, error)
	NetworkConnect(ctx context.Context, name string, opts client.NetworkConnectOptions) (client.NetworkConnectResult, error)
	NetworkDisconnect(ctx context.Context, name string, opts client.NetworkDisconnectOptions) (client.NetworkDisconnectResult, error)
	NetworkRemove(ctx context.Context, name string, opts client.NetworkRemoveOptions) (client.NetworkRemoveResult, error)
	ExecCreate(ctx context.Context, id string, opts client.ExecCreateOptions) (client.ExecCreateResult, error)
	ExecAttach(ctx context.Context, id string, opts client.ExecAttachOptions) (client.ExecAttachResult, error)
	ExecInspect(ctx context.Context, id string, opts client.ExecInspectOptions) (client.ExecInspectResult, error)
	CopyToContainer(ctx context.Context, id string, opts client.CopyToContainerOptions) (client.CopyToContainerResult, error)
	CopyFromContainer(ctx context.Context, id string, opts client.CopyFromContainerOptions) (client.CopyFromContainerResult, error)
}

// Engine describes the daemon the driver reached.
type Engine struct {
	Host     string
	Version  string
	Rootless bool
	UserNS   bool
	Seccomp  bool
}

// Options tune the driver. The zero value is the default.
type Options struct {
	DB  *pgxpool.Pool
	Log *slog.Logger
	// Memory is the memory limit of each sandbox in bytes; 0 means DefaultMemory.
	Memory int64
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// Network is the internal bridge network sandboxes join; empty means
	// DefaultNetwork.
	Network string
	// ProxyURL is the egress proxy as a sandbox reaches it, an http or https
	// URL with no user, path or query; empty means DefaultProxyURL.
	ProxyURL string
	// ProxyCAFile is the public CA bundle an https ProxyURL's certificate
	// chains to. It is required with https and copied into every sandbox
	// with the system roots.
	ProxyCAFile string
	// EditorImage is the code editor container image; empty means DefaultEditorImage.
	EditorImage string
	// EditorBaseURL is the public editor gate origin; empty means editorgate.DefaultBaseURL.
	EditorBaseURL string
}

// Driver runs sandboxes as Docker containers. It keeps the egress book in
// memory; the containers carry labels, so Sweep can still find one an
// earlier process left behind.
type Driver struct {
	api           engine
	db            *pgxpool.Pool
	log           *slog.Logger
	closer        io.Closer
	memory        int64
	now           func() time.Time
	engine        Engine
	network       string
	proxy         *url.URL
	proxyCABundle []byte
	editorImage   string
	editorBaseURL string

	mu          sync.Mutex
	boxes       map[string]box
	editorLocks map[string]*editorLock
	cond        *sync.Cond
}

type editorLock struct {
	rw      sync.RWMutex
	touchMu sync.Mutex
	active  *touchCall
}

type touchCall struct {
	done chan struct{}
	err  error
}

type box struct {
	spec            runtime.Spec
	expires         time.Time
	paused          bool
	network         string
	ip              netip.Addr
	secret          [32]byte
	lease           uint64
	nextLease       uint64
	ctx             context.Context
	cancel          context.CancelFunc
	inFlight        int
	editorIP        netip.Addr
	editorSecret    [32]byte
	editorLease     uint64
	editorConnToken string
	editorCtx       context.Context
	editorCancel    context.CancelFunc
	editorFlight    int
	editorTouched   time.Time
}

var _ runtime.SandboxProvider = (*Driver)(nil)

// Open connects to the engine from the environment (DOCKER_HOST and the
// other DOCKER_ variables, or the default socket) and checks it answers.
func Open(ctx context.Context, opts Options) (*Driver, error) {
	cli, err := client.New(client.FromEnv)
	if err != nil {
		return nil, fmt.Errorf("docker: client: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, pingTimeout)
	defer cancel()
	ping, err := cli.Ping(ctx, client.PingOptions{NegotiateAPIVersion: true})
	if err != nil {
		_ = cli.Close()
		return nil, fmt.Errorf("docker: engine at %s: %w", cli.DaemonHost(), err)
	}
	if ping.OSType != "" && ping.OSType != "linux" {
		_ = cli.Close()
		return nil, fmt.Errorf("docker: engine at %s runs %s containers, not linux", cli.DaemonHost(), ping.OSType)
	}
	info, err := cli.Info(ctx, client.InfoOptions{})
	if err != nil {
		_ = cli.Close()
		return nil, fmt.Errorf("docker: engine info: %w", err)
	}
	d, err := newDriver(cliEngine{cli}, opts)
	if err != nil {
		_ = cli.Close()
		return nil, err
	}
	d.closer = cli
	d.engine = Engine{Host: cli.DaemonHost(), Version: info.Info.ServerVersion}
	for _, opt := range info.Info.SecurityOptions {
		switch {
		case strings.Contains(opt, "name=rootless"):
			d.engine.Rootless = true
		case strings.Contains(opt, "name=userns"):
			d.engine.UserNS = true
		case strings.Contains(opt, "name=seccomp"):
			d.engine.Seccomp = true
		}
	}
	return d, nil
}

func newDriver(api engine, opts Options) (*Driver, error) {
	if opts.Memory <= 0 {
		opts.Memory = DefaultMemory
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	netName := strings.TrimSpace(opts.Network)
	if netName == "" {
		netName = DefaultNetwork
	}
	raw := strings.TrimSpace(opts.ProxyURL)
	if raw == "" {
		raw = DefaultProxyURL
	}
	proxy, err := ParseProxyURL(raw)
	if err != nil {
		return nil, err
	}
	var bundle []byte
	if proxy.Scheme == "https" {
		if bundle, err = buildProxyCABundle(strings.TrimSpace(opts.ProxyCAFile)); err != nil {
			return nil, err
		}
	}
	base := strings.TrimSpace(opts.EditorBaseURL)
	if base == "" {
		base = editorgate.DefaultBaseURL
	}
	d := &Driver{
		api:           api,
		db:            opts.DB,
		log:           opts.Log,
		memory:        opts.Memory,
		now:           opts.Now,
		network:       netName,
		proxy:         proxy,
		proxyCABundle: bundle,
		editorImage:   strings.TrimSpace(opts.EditorImage),
		editorBaseURL: base,
		boxes:         map[string]box{},
	}
	d.cond = sync.NewCond(&d.mu)
	return d, nil
}

func (d *Driver) editorImageRef() string {
	if img := strings.TrimSpace(d.editorImage); img != "" {
		return img
	}
	return DefaultEditorImage
}

// ParseProxyURL checks raw is an http or https URL with a host and no user,
// path, query or fragment, so the driver can add the sandbox id as the user.
func ParseProxyURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return nil, fmt.Errorf("docker: proxy URL %q must be http(s)://host[:port]", raw)
	}
	return &url.URL{Scheme: u.Scheme, Host: u.Host}, nil
}

// Where sandboxd finds its own system roots (Debian first, then the other
// common path), and where a sandbox finds the bundle the driver copies in.
var systemRootFiles = []string{"/etc/ssl/certs/ca-certificates.crt", "/etc/ssl/cert.pem"}

const (
	proxyCABundlePath = "/etc/upmo/ca-bundle.crt"
	systemBundleDir   = "/etc/ssl/certs"
)

// buildProxyCABundle returns sandboxd's system roots followed by the private
// CA in caFile, the bundle a sandbox verifies the proxy and the public hosts
// it tunnels to with. A CA file that is not public certificates only, or no
// system roots, fails closed.
func buildProxyCABundle(caFile string) ([]byte, error) {
	private, err := tlscheck.PublicCABytes(caFile)
	if err != nil {
		return nil, fmt.Errorf("docker: https proxy: %w", err)
	}
	for _, path := range systemRootFiles {
		roots, err := os.ReadFile(path) // #nosec G304 -- fixed system paths
		if err == nil {
			return slices.Concat(roots, []byte("\n"), private), nil
		}
	}
	return nil, errors.New("docker: https proxy: no system CA roots in " + strings.Join(systemRootFiles, " or "))
}

// copyProxyCABundle copies the CA bundle into a created, not yet started
// container: /etc/upmo/ca-bundle.crt always, and /etc/ssl/certs/ca-certificates.crt
// when the image has that directory, so tools that read only the system
// bundle (git and libcurl for the proxy itself) trust the proxy too. The
// files stay root-owned, mode 0644.
func (d *Driver) copyProxyCABundle(ctx context.Context, name string) error {
	if d.proxy.Scheme != "https" {
		return nil
	}
	now := d.now().UTC()
	upmo, err := caTar(now, d.proxyCABundle, "etc/", "etc/upmo/", strings.TrimPrefix(proxyCABundlePath, "/"))
	if err != nil {
		return err
	}
	if _, err := d.api.CopyToContainer(ctx, name, rootCopyOptions("/", upmo)); err != nil {
		return fmt.Errorf("docker: copy proxy CA bundle: %w", err)
	}
	system, err := caTar(now, d.proxyCABundle, "ca-certificates.crt")
	if err != nil {
		return err
	}
	if _, err := d.api.CopyToContainer(ctx, name, rootCopyOptions(systemBundleDir, system)); err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("docker: copy system CA bundle: %w", err)
	}
	return nil
}

// Engine returns what Open learnt about the daemon.
func (d *Driver) Engine() Engine { return d.engine }

// Network returns the name of the network sandboxes join.
func (d *Driver) Network() string { return d.network }

// Close releases the engine client.
func (d *Driver) Close() error {
	if d.closer == nil {
		return nil
	}
	return d.closer.Close()
}

// Create admits spec, makes sure the image and the sandbox network are
// present, and starts a container on that network, pointed at the egress
// proxy, with the fixed resource shape.
func (d *Driver) Create(ctx context.Context, spec runtime.Spec) (runtime.Sandbox, error) {
	if err := ctx.Err(); err != nil {
		return runtime.Sandbox{}, err
	}
	spec, err := runtime.CheckSpec(spec)
	if err != nil {
		return runtime.Sandbox{}, err
	}
	defer clear(spec.ProxySecret)
	place, err := runtime.Place(spec.Tier, runtime.PlatformCompose)
	if err != nil {
		return runtime.Sandbox{}, runtime.ErrIsolation
	}
	uid, err := uuid.NewV7()
	if err != nil {
		return runtime.Sandbox{}, err
	}
	id := uid.String()
	secret := slices.Clone(spec.ProxySecret)
	if d.db != nil && len(secret) != 32 {
		return runtime.Sandbox{}, fmt.Errorf("docker: proxy secret required with sandbox database")
	}
	if d.db == nil && len(secret) == 0 {
		secret = make([]byte, 32)
		if _, err := rand.Read(secret); err != nil {
			return runtime.Sandbox{}, err
		}
	}
	defer clear(secret)
	hash := sha256.Sum256(secret)
	netName := sandboxNetworkName(id)
	if err := d.ensureImage(ctx, spec.Image); err != nil {
		return runtime.Sandbox{}, err
	}
	proxyIP, err := d.ensureSandboxNetwork(ctx, netName)
	if err != nil {
		d.cleanup(ctx, id)
		return runtime.Sandbox{}, err
	}
	if d.db != nil {
		if _, err := d.db.Exec(ctx, `SELECT gateway.attach_sandbox_credential($1::uuid, $2, $3)`, spec.Task, id, hash[:]); err != nil {
			d.cleanup(ctx, id)
			return runtime.Sandbox{}, fmt.Errorf("keys: worker unavailable: sandbox credential binding")
		}
		bound := make(map[string]struct{}, len(spec.Credentials))
		for _, c := range spec.Credentials {
			if _, exists := bound[c.Ref]; exists {
				continue
			}
			bound[c.Ref] = struct{}{}
			if _, err := d.db.Exec(ctx, `SELECT gateway.bind_sandbox_credential($1, $2, $3)`, id, c.Ref, hash[:]); err != nil {
				d.cleanup(ctx, id)
				return runtime.Sandbox{}, fmt.Errorf("keys: worker unavailable: sandbox credential binding")
			}
		}
	}

	expires := d.now().UTC().Add(spec.TTL)
	shape := runtime.ResourceShape()
	labels := map[string]string{
		labelSandbox: id,
		labelTask:    spec.Task,
		labelTier:    spec.Tier,
		labelExpires: expires.Format(time.RFC3339Nano),
	}
	pids := int64(shape.PIDs)
	init := true
	opts := client.ContainerCreateOptions{
		Name: containerName(id),
		Config: &container.Config{
			Image:      spec.Image,
			Entrypoint: []string{"sleep", "infinity"},
			Cmd:        []string{},
			WorkingDir: ScratchDir,
			Hostname:   "sandbox",
			Labels:     labels,
			Env:        d.proxyEnv(id, secret, proxyIP.String()),
		},
		NetworkingConfig: &network.NetworkingConfig{
			EndpointsConfig: map[string]*network.EndpointSettings{netName: {}},
		},
		HostConfig: &container.HostConfig{
			NetworkMode:   container.NetworkMode(netName),
			Runtime:       place.Runtime,
			CapDrop:       []string{"ALL"},
			CapAdd:        slices.Clone(keepCaps),
			SecurityOpt:   []string{"no-new-privileges:true"},
			RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyDisabled},
			Init:          &init,
			Resources: container.Resources{
				NanoCPUs:   int64(shape.Burst) * 1e9,
				CPUShares:  int64(shape.CPU) * 1024,
				PidsLimit:  &pids,
				Memory:     d.memory,
				MemorySwap: d.memory,
			},
			Mounts: []mount.Mount{{
				Type:          mount.TypeVolume,
				Source:        volumeName(id),
				Target:        ScratchDir,
				VolumeOptions: &mount.VolumeOptions{NoCopy: true, Labels: labels},
			}},
		},
	}
	if _, err := d.api.ContainerCreate(ctx, opts); err != nil {
		d.cleanup(ctx, id)
		return runtime.Sandbox{}, fmt.Errorf("docker: create: %w", err)
	}
	if err := d.copyProxyCABundle(ctx, containerName(id)); err != nil {
		d.cleanup(ctx, id)
		return runtime.Sandbox{}, err
	}
	if _, err := d.api.ContainerStart(ctx, containerName(id), client.ContainerStartOptions{}); err != nil {
		d.cleanup(ctx, id)
		return runtime.Sandbox{}, fmt.Errorf("docker: start: %w", err)
	}

	d.mu.Lock()
	leaseCtx, leaseCancel := context.WithCancel(context.Background())
	spec.ProxySecret = nil
	d.boxes[id] = box{spec: spec, expires: expires, network: netName, secret: hash, lease: 1, nextLease: 1, ctx: leaseCtx, cancel: leaseCancel}
	d.mu.Unlock()
	inspect, err := d.api.ContainerInspect(ctx, containerName(id), client.ContainerInspectOptions{})
	if err != nil {
		_ = d.Destroy(context.WithoutCancel(ctx), id)
		return runtime.Sandbox{}, fmt.Errorf("docker: inspect sandbox: %w", err)
	}
	ip, err := sandboxNetworkIP(inspect, netName)
	if err != nil {
		_ = d.Destroy(context.WithoutCancel(ctx), id)
		return runtime.Sandbox{}, err
	}
	d.mu.Lock()
	b := d.boxes[id]
	b.ip = netip.MustParseAddr(ip)
	d.boxes[id] = b
	d.mu.Unlock()
	return runtime.Sandbox{ID: id, Tier: spec.Tier, Shape: shape, Expires: expires}, nil
}

// proxyEnv points every common proxy variable at the egress proxy, with the
// sandbox id as the Basic user name the proxy reads. Both cases are set,
// because curl reads only the lower-case http_proxy. NO_PROXY stays unset,
// so every HTTP and HTTPS request goes to the proxy. An http proxy is named
// by host, sandboxd's address on the sandbox network. An https proxy is named
// by its host name, the name its certificate carries, and the common CA
// variables point at the bundle copyProxyCABundle writes.
func (d *Driver) proxyEnv(id string, secret []byte, host string) []string {
	u := *d.proxy
	if u.Scheme == "https" {
		host = d.proxy.Hostname()
	}
	u.Host = net.JoinHostPort(host, proxyPort(d.proxy))
	u.User = url.UserPassword("sandbox", base64.RawURLEncoding.EncodeToString(secret))
	v := u.String()
	env := make([]string, 0, 11)
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY"} {
		env = append(env, k+"="+v, strings.ToLower(k)+"="+v)
	}
	if u.Scheme == "https" {
		for _, k := range []string{"SSL_CERT_FILE", "CURL_CA_BUNDLE", "REQUESTS_CA_BUNDLE", "GIT_SSL_CAINFO", "NODE_EXTRA_CA_CERTS"} {
			env = append(env, k+"="+proxyCABundlePath)
		}
	}
	return env
}

// caTar archives data under each name that is a file and makes each name
// ending in / a directory, root-owned, 0755 for directories and 0644 for
// files.
func caTar(now time.Time, data []byte, names ...string) (*bytes.Buffer, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, name := range names {
		hdr := &tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o644, Size: int64(len(data)), ModTime: now}
		if strings.HasSuffix(name, "/") {
			hdr = &tar.Header{Typeflag: tar.TypeDir, Name: name, Mode: 0o755, ModTime: now}
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return nil, err
		}
		if hdr.Typeflag == tar.TypeReg {
			if _, err := tw.Write(data); err != nil {
				return nil, err
			}
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return &buf, nil
}

func proxyPort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	return "3128"
}

func sandboxNetworkName(id string) string { return "upmo-sbx-" + id }

func (d *Driver) ensureSandboxNetwork(ctx context.Context, name string) (netip.Addr, error) {
	res, err := d.api.NetworkInspect(ctx, name, client.NetworkInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		_, err = d.api.NetworkCreate(ctx, name, client.NetworkCreateOptions{Driver: "bridge", Internal: true, Labels: map[string]string{labelNetwork: "egress"}})
		if err != nil && !cerrdefs.IsConflict(err) {
			return netip.Addr{}, fmt.Errorf("docker: create network %s: %w", name, err)
		}
		res, err = d.api.NetworkInspect(ctx, name, client.NetworkInspectOptions{})
	}
	if err != nil {
		return netip.Addr{}, fmt.Errorf("docker: network %s: %w", name, err)
	}
	if !res.Network.Internal {
		return netip.Addr{}, fmt.Errorf("docker: network %s is not internal", name)
	}
	selfName, _ := os.Hostname()
	self := strings.TrimSpace(selfName)
	if self == "" {
		return netip.Addr{}, fmt.Errorf("docker: sandboxd container identity unavailable")
	}
	connect := client.NetworkConnectOptions{Container: self}
	if d.proxy.Scheme == "https" {
		// Sandboxes reach the proxy by the name its certificate carries.
		connect.EndpointConfig = &network.EndpointSettings{Aliases: []string{d.proxy.Hostname()}}
	}
	if _, err := d.api.NetworkConnect(ctx, name, connect); err != nil && !cerrdefs.IsConflict(err) {
		return netip.Addr{}, fmt.Errorf("docker: connect sandboxd network: %w", err)
	}
	inspect, err := d.api.ContainerInspect(ctx, self, client.ContainerInspectOptions{})
	if err != nil {
		return netip.Addr{}, fmt.Errorf("docker: inspect sandboxd: %w", err)
	}
	ip, err := sandboxNetworkIP(inspect, name)
	if err != nil {
		return netip.Addr{}, err
	}
	return netip.ParseAddr(ip)
}

func sandboxNetworkIP(res client.ContainerInspectResult, name string) (string, error) {
	if res.Container.NetworkSettings == nil || res.Container.NetworkSettings.Networks == nil {
		return "", fmt.Errorf("docker: no network settings for %s", name)
	}
	ep := res.Container.NetworkSettings.Networks[name]
	if ep == nil || !ep.IPAddress.IsValid() {
		return "", fmt.Errorf("docker: no IP on network %s", name)
	}
	return ep.IPAddress.String(), nil
}

func (d *Driver) removeNetwork(ctx context.Context, id, name string) error {
	if _, err := d.api.NetworkDisconnect(ctx, name, client.NetworkDisconnectOptions{Container: containerName(id), Force: true}); err != nil && !cerrdefs.IsNotFound(err) {
		return err
	}
	selfName, _ := os.Hostname()
	self := strings.TrimSpace(selfName)
	if self != "" {
		if _, err := d.api.NetworkDisconnect(ctx, name, client.NetworkDisconnectOptions{Container: self, Force: true}); err != nil && !cerrdefs.IsNotFound(err) {
			return err
		}
	}
	if _, err := d.api.NetworkRemove(ctx, name, client.NetworkRemoveOptions{}); err != nil && !cerrdefs.IsNotFound(err) {
		return err
	}
	return nil
}

// ensureImage uses a local image when there is one and pulls it otherwise.
func (d *Driver) ensureImage(ctx context.Context, image string) error {
	_, err := d.api.ImageInspect(ctx, image)
	if err == nil {
		return nil
	}
	if !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("docker: image %s: %w", image, err)
	}
	pull, err := d.api.ImagePull(ctx, image, client.ImagePullOptions{})
	if err != nil {
		return fmt.Errorf("docker: pull %s: %w", image, err)
	}
	defer func() { _ = pull.Close() }()
	if err := pull.Wait(ctx); err != nil {
		return fmt.Errorf("docker: pull %s: %w", image, err)
	}
	return nil
}

// Pause stops the container and keeps it and its scratch volume, so the
// files stay readable while the sandbox holds no CPU or memory.
func (d *Driver) Pause(ctx context.Context, id string) error {
	id, _, ok := d.live(id)
	if !ok {
		return runtime.ErrNotFound
	}
	revokeErr := d.revoke(id, "pause")
	timeout := stopSeconds
	if _, err := d.api.ContainerStop(ctx, containerName(id), client.ContainerStopOptions{Timeout: &timeout}); err != nil {
		if cerrdefs.IsNotFound(err) {
			d.forget(id)
			return runtime.ErrNotFound
		}
		return fmt.Errorf("docker: stop: %w", err)
	}
	d.mu.Lock()
	if b, ok := d.boxes[id]; ok {
		b.paused = true
		d.boxes[id] = b
	}
	d.mu.Unlock()
	return revokeErr
}

// Destroy removes the container, its anonymous volumes and its scratch volume.
func (d *Driver) Destroy(ctx context.Context, id string) error {
	id, _, ok := d.live(id)
	if !ok {
		return runtime.ErrNotFound
	}
	revokeErr := d.revoke(id, "destroy")
	if err := d.remove(ctx, id); err != nil {
		return err
	}
	d.forget(id)
	return revokeErr
}

// Sweep removes expired sandbox containers and idle code editors, and returns
// how many it removed.
func (d *Driver) Sweep(ctx context.Context) (int, error) {
	n, sandboxErr := d.sweepExpiredSandboxes(ctx)
	idle, editorErr := d.sweepIdleEditors(ctx)
	return n + idle, errors.Join(sandboxErr, editorErr)
}

func (d *Driver) sweepExpiredSandboxes(ctx context.Context) (int, error) {
	list, err := d.api.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: client.Filters{}.Add("label", labelSandbox),
	})
	if err != nil {
		return 0, fmt.Errorf("docker: list: %w", err)
	}
	now := d.now().UTC()
	removed := 0
	var errs []error
	for _, c := range list.Items {
		if c.Labels[labelEditor] == "1" {
			continue
		}
		id := c.Labels[labelSandbox]
		if _, err := uuid.Parse(id); err != nil {
			continue
		}
		// An expiry the driver cannot read is treated as passed: the
		// container carries the sandbox label, so it is ours to reclaim.
		if expires, err := time.Parse(time.RFC3339Nano, c.Labels[labelExpires]); err == nil && now.Before(expires) {
			continue
		}
		if revokeErr := d.revoke(id, "sweep"); revokeErr != nil {
			errs = append(errs, revokeErr)
		}
		if err := d.remove(ctx, id); err != nil {
			errs = append(errs, err)
			continue
		}
		d.forget(id)
		removed++
	}
	return removed, errors.Join(errs...)
}

// Egress returns the allow-list and credentials of a live, unpaused sandbox
// for the egress proxy. An editor egress id allows only GalleryHost while
// that sandbox's editor is running.
func (d *Driver) Egress(id string) ([]string, []runtime.Credential, bool) {
	if sandboxID, editorID := runtime.SandboxFromEditorEgress(id); editorID {
		_, b, ok := d.live(sandboxID)
		if !ok || b.paused {
			return nil, nil, false
		}
		open, err := d.editorOpen(context.Background(), sandboxID)
		if err != nil || open == 0 {
			return nil, nil, false
		}
		return []string{runtime.GalleryHost}, nil, true
	}
	_, b, ok := d.live(id)
	if !ok || b.paused {
		return nil, nil, false
	}
	return slices.Clone(b.spec.Allow), slices.Clone(b.spec.Credentials), true
}

// Authenticate is fail-closed until the per-sandbox network identity lands.
func (d *Driver) Authenticate(source netip.Addr, secret []byte) (egress.Principal, bool) {
	d.mu.Lock()
	got := sha256.Sum256(secret)
	var result egress.Principal
	found := false
	editorSandbox := ""
	for id, b := range d.boxes {
		valid := source.IsValid() && source == b.ip && d.now().UTC().Before(b.expires) && !b.paused && b.lease != 0
		equal := subtle.ConstantTimeCompare(got[:], b.secret[:])
		if valid && len(secret) == 32 && equal == 1 {
			result = egress.Principal{ID: id, Allow: slices.Clone(b.spec.Allow), Creds: slices.Clone(b.spec.Credentials), Lease: b.lease}
			found = true
		}
		evalid := source.IsValid() && source == b.editorIP && d.now().UTC().Before(b.expires) && b.editorLease != 0 && !b.paused
		equal = subtle.ConstantTimeCompare(got[:], b.editorSecret[:])
		if evalid && len(secret) == 32 && equal == 1 {
			result = egress.Principal{ID: runtime.EditorEgressID(id), Allow: []string{runtime.GalleryHost}, Lease: b.editorLease}
			editorSandbox = id
			found = true
		}
	}
	if !found {
		var dummy [32]byte
		_ = subtle.ConstantTimeCompare(got[:], dummy[:])
		d.mu.Unlock()
		return egress.Principal{}, false
	}
	d.mu.Unlock()
	if editorSandbox != "" {
		open, err := d.editorOpen(context.Background(), editorSandbox)
		if err != nil || open == 0 {
			return egress.Principal{}, false
		}
	}
	return result, true
}

// Acquire is fail-closed until the driver tracks revocable request leases.
func (d *Driver) Acquire(id string, token uint64) (func(), context.Context, bool) {
	d.mu.Lock()
	if sandboxID, editor := runtime.SandboxFromEditorEgress(id); editor {
		b, ok := d.boxes[sandboxID]
		if !ok || token == 0 || b.editorLease != token || b.paused || !d.now().UTC().Before(b.expires) {
			d.mu.Unlock()
			return nil, context.Background(), false
		}
		b.editorFlight++
		d.boxes[sandboxID] = b
		held, cancel := context.WithCancel(b.editorCtx)
		d.mu.Unlock()
		var once sync.Once
		return func() {
			once.Do(func() {
				cancel()
				d.mu.Lock()
				if cur, ok := d.boxes[sandboxID]; ok {
					cur.editorFlight--
					d.boxes[sandboxID] = cur
				}
				d.cond.Broadcast()
				d.mu.Unlock()
			})
		}, held, true
	}
	b, ok := d.boxes[id]
	if !ok || token == 0 || b.lease != token || b.paused || !d.now().UTC().Before(b.expires) {
		d.mu.Unlock()
		return nil, context.Background(), false
	}
	b.inFlight++
	d.boxes[id] = b
	held, cancel := context.WithCancel(b.ctx)
	d.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			cancel()
			d.mu.Lock()
			if cur, ok := d.boxes[id]; ok {
				cur.inFlight--
				d.boxes[id] = cur
			}
			d.cond.Broadcast()
			d.mu.Unlock()
		})
	}, held, true
}

func (d *Driver) revoke(id, reason string) error {
	d.mu.Lock()
	isEditor := false
	if sandboxID, editor := runtime.SandboxFromEditorEgress(id); editor {
		id = sandboxID
		isEditor = true
	}
	b, ok := d.boxes[id]
	if !ok {
		d.mu.Unlock()
		return nil
	}
	if isEditor {
		b.editorLease = 0
		b.editorIP = netip.Addr{}
		clear(b.editorSecret[:])
		if b.editorCancel != nil {
			b.editorCancel()
		}
	} else {
		b.lease = 0
		b.ip = netip.Addr{}
		clear(b.secret[:])
		b.editorLease = 0
		b.editorIP = netip.Addr{}
		clear(b.editorSecret[:])
		if b.cancel != nil {
			b.cancel()
		}
		if b.editorCancel != nil {
			b.editorCancel()
		}
	}
	d.boxes[id] = b
	timedOut := false
	timer := time.AfterFunc(egress.RevokeTimeout, func() { d.mu.Lock(); timedOut = true; d.cond.Broadcast(); d.mu.Unlock() })
	for ((isEditor && b.editorFlight > 0) || (!isEditor && (b.inFlight > 0 || b.editorFlight > 0))) && !timedOut {
		d.cond.Wait()
		b = d.boxes[id]
	}
	stillInFlight := (isEditor && b.editorFlight > 0) || (!isEditor && (b.inFlight > 0 || b.editorFlight > 0))
	timer.Stop()
	d.mu.Unlock()
	if stillInFlight {
		if d.log != nil {
			d.log.Warn("lease_revoke_timeout", "sandbox", id, "reason", reason)
		}
		return egress.ErrRevokeTimeout
	}
	return nil
}

// PTY is not built in the Docker driver.
func (d *Driver) PTY(context.Context, string, runtime.Size) (io.ReadWriteCloser, error) {
	return nil, runtime.ErrUnsupported
}

// Expose is not built in the Docker driver.
func (d *Driver) Expose(context.Context, string, int) (runtime.Endpoint, error) {
	return runtime.Endpoint{}, runtime.ErrUnsupported
}

// live returns the trimmed id and the sandbox, and forgets one whose TTL has
// passed; Sweep reclaims its container.
func (d *Driver) live(id string) (string, box, bool) {
	id = strings.TrimSpace(id)
	d.mu.Lock()
	defer d.mu.Unlock()
	b, ok := d.boxes[id]
	if !ok {
		return id, box{}, false
	}
	if !d.now().UTC().Before(b.expires) {
		delete(d.boxes, id)
		delete(d.editorLocks, id)
		return id, box{}, false
	}
	return id, b, true
}

func (d *Driver) forget(id string) {
	d.mu.Lock()
	delete(d.boxes, id)
	delete(d.editorLocks, id)
	d.mu.Unlock()
}

// ActiveSeats returns the number of live, unexpired sandboxes held by this driver.
func (d *Driver) ActiveSeats() int {
	now := d.now().UTC()
	d.mu.Lock()
	defer d.mu.Unlock()
	count := 0
	for id, b := range d.boxes {
		if !now.Before(b.expires) {
			delete(d.boxes, id)
			delete(d.editorLocks, id)
			continue
		}
		count++
	}
	return count
}

// remove force-removes the container with its anonymous volumes, then the
// named scratch volume. Either already gone is not an error.
func (d *Driver) remove(ctx context.Context, id string) error {
	lk := d.editorLockFor(id)
	lk.rw.Lock()
	defer func() {
		lk.rw.Unlock()
		d.mu.Lock()
		if _, ok := d.boxes[id]; !ok {
			delete(d.editorLocks, id)
		}
		d.mu.Unlock()
	}()
	d.mu.Lock()
	if b, ok := d.boxes[id]; ok {
		b.editorConnToken = ""
		b.editorTouched = time.Time{}
		d.boxes[id] = b
	}
	d.mu.Unlock()
	if err := d.removeEditor(ctx, id); err != nil {
		return err
	}
	netName := sandboxNetworkName(id)
	_, err := d.api.ContainerRemove(ctx, containerName(id), client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	if err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("docker: remove: %w", err)
	}
	_, err = d.api.VolumeRemove(ctx, volumeName(id), client.VolumeRemoveOptions{Force: true})
	if err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("docker: remove volume: %w", err)
	}
	if err := d.removeNetwork(ctx, id, netName); err != nil {
		return fmt.Errorf("docker: remove network: %w", err)
	}
	return nil
}

// cleanup removes what a failed Create left behind, even when ctx has ended.
func (d *Driver) cleanup(ctx context.Context, id string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupLimit)
	defer cancel()
	_ = d.remove(ctx, id)
}

func containerName(id string) string { return namePrefix + id }

func volumeName(id string) string { return namePrefix + id + "-scratch" }
