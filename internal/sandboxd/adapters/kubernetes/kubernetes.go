// Package kubernetes is the Kubernetes API driver for the container tier.
// Each sandbox is one Pod with a PVC scratch volume at /scratch,
// no host mounts and the fixed resource shape.
//
// Open reads kubeconfig from KUBECONFIG or the default location, or the
// in-cluster service account when sandboxd runs inside a cluster.
package kubernetes

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/upmo-ai/upmo/internal/runtime"
	"github.com/upmo-ai/upmo/internal/sandboxd/editorgate"
	"github.com/upmo-ai/upmo/internal/sandboxd/egress"
)

const (
	// ScratchDir is where the scratch volume is mounted, and where a
	// relative path or a command with no directory starts.
	ScratchDir = "/scratch"

	containerName = "sandbox"
	namePrefix    = "upmo-sandbox-"

	labelSandbox = "ai.upmo.sandbox"
	labelTask    = "ai.upmo.task"
	labelTier    = "ai.upmo.tier"
	labelExpires = "ai.upmo.expires"

	defaultNamespace = "default"
	configTimeout    = 10 * time.Second
	pauseTimeout     = 10 * time.Second
	// DefaultProxyURL is where an editor Pod reaches the egress proxy when
	// Options.ProxyURL is empty (same default as the Docker driver).
	DefaultProxyURL = "http://host.docker.internal:3128"
)

// ErrPaused reports a command sent to a paused sandbox. Its files can still
// be read and written.
var ErrPaused = errors.New("kubernetes: sandbox is paused")

// Options tune the driver. The zero value is the default.
type Options struct {
	// Namespace holds sandbox Pods; empty means default or UPMO_SANDBOX_NAMESPACE.
	Namespace string
	// EditorImage is the code editor container image; empty means DefaultEditorImage.
	EditorImage string
	// EditorBaseURL is the public editor gate origin; empty means editorgate.DefaultBaseURL.
	EditorBaseURL string
	// ProxyURL is the egress proxy as an editor Pod reaches it, an http(s) URL
	// with no user, path or query; empty means DefaultProxyURL.
	ProxyURL string
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// ConfigLoader builds REST config; nil uses kubeconfig or in-cluster rules.
	ConfigLoader func() (*rest.Config, error)
	// Client builds the cluster API from REST config; nil uses the real client.
	Client func(*rest.Config) (kubernetes.Interface, error)
}

// Driver runs sandboxes as Kubernetes Pods.
type Driver struct {
	api           cluster
	ns            string
	now           func() time.Time
	editorImage   string
	editorBaseURL string
	proxy         *url.URL

	mu    sync.Mutex
	boxes map[string]box
}

type box struct {
	spec    runtime.Spec
	expires time.Time
	paused  bool
}

var _ runtime.SandboxProvider = (*Driver)(nil)

// Open connects to the cluster from kubeconfig or in-cluster config and checks
// the API answers.
func Open(ctx context.Context, opts Options) (*Driver, error) {
	load := opts.ConfigLoader
	if load == nil {
		load = loadRESTConfig
	}
	cfg, err := load()
	if err != nil {
		return nil, fmt.Errorf("kubernetes: no kubeconfig or in-cluster config: %w", err)
	}
	build := opts.Client
	if build == nil {
		build = func(cfg *rest.Config) (kubernetes.Interface, error) {
			return kubernetes.NewForConfig(cfg)
		}
	}
	cs, err := build(cfg)
	if err != nil {
		return nil, fmt.Errorf("kubernetes: client: %w", err)
	}
	ns := strings.TrimSpace(opts.Namespace)
	if ns == "" {
		ns = strings.TrimSpace(os.Getenv("UPMO_SANDBOX_NAMESPACE"))
	}
	if ns == "" {
		ns = defaultNamespace
	}
	k := newKubeClient(cs, cfg, ns)
	checkCtx, cancel := context.WithTimeout(ctx, configTimeout)
	defer cancel()
	if _, err := k.GetPod(checkCtx, "upmo-sandbox-config-check"); err != nil {
		if !apierrors.IsNotFound(err) && !apierrors.IsForbidden(err) {
			return nil, fmt.Errorf("kubernetes: api at %s: %w", cfg.Host, err)
		}
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	base := strings.TrimSpace(opts.EditorBaseURL)
	if base == "" {
		base = editorgate.DefaultBaseURL
	}
	raw := strings.TrimSpace(opts.ProxyURL)
	if raw == "" {
		raw = DefaultProxyURL
	}
	proxy, err := ParseProxyURL(raw)
	if err != nil {
		return nil, err
	}
	return &Driver{
		api:           k,
		ns:            ns,
		now:           opts.Now,
		editorImage:   strings.TrimSpace(opts.EditorImage),
		editorBaseURL: base,
		proxy:         proxy,
		boxes:         map[string]box{},
	}, nil
}

func loadRESTConfig() (*rest.Config, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	overrides := &clientcmd.ConfigOverrides{}
	cfg := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, overrides)
	restCfg, err := cfg.ClientConfig()
	if err == nil {
		return restCfg, nil
	}
	inCluster, icErr := rest.InClusterConfig()
	if icErr != nil {
		return nil, errors.Join(err, icErr)
	}
	return inCluster, nil
}

// Create admits spec and starts a Pod with no host mounts and the fixed shape.
func (d *Driver) Create(ctx context.Context, spec runtime.Spec) (runtime.Sandbox, error) {
	if err := ctx.Err(); err != nil {
		return runtime.Sandbox{}, err
	}
	spec, err := runtime.CheckSpec(spec)
	if err != nil {
		return runtime.Sandbox{}, err
	}
	place, err := runtime.Place(spec.Tier, runtime.PlatformKubernetes)
	if err != nil {
		return runtime.Sandbox{}, runtime.ErrIsolation
	}
	uid, err := uuid.NewV7()
	if err != nil {
		return runtime.Sandbox{}, err
	}
	id := uid.String()
	expires := d.now().UTC().Add(spec.TTL)
	shape := runtime.ResourceShape()
	podLabels := map[string]string{
		labelSandbox: id,
		labelTask:    spec.Task,
		labelTier:    spec.Tier,
		labelExpires: expires.Format(time.RFC3339Nano),
	}
	mem := int64(2 << 30)
	if _, err := d.api.CreatePVC(ctx, scratchPVC(id, podLabels)); err != nil {
		return runtime.Sandbox{}, fmt.Errorf("kubernetes: create scratch pvc: %w", err)
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:   podName(id),
			Labels: podLabels,
		},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			Hostname:      "sandbox",
			Volumes: []corev1.Volume{{
				Name: scratchVolumeName,
				VolumeSource: corev1.VolumeSource{
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
						ClaimName: scratchPVCName(id),
					},
				},
			}},
			Containers: []corev1.Container{{
				Name:            containerName,
				Image:           spec.Image,
				Command:         []string{"sleep", "infinity"},
				WorkingDir:      ScratchDir,
				ImagePullPolicy: corev1.PullIfNotPresent,
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: boolPtr(false),
					Capabilities: &corev1.Capabilities{
						Drop: []corev1.Capability{"ALL"},
						Add:  capabilityAdds(),
					},
				},
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:              cpuQuantity(shape.Burst),
						corev1.ResourceMemory:           memoryQuantity(mem),
						corev1.ResourceEphemeralStorage: resourceQuantity("1Gi"),
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    cpuQuantity(shape.CPU),
						corev1.ResourceMemory: memoryQuantity(mem),
					},
				},
				VolumeMounts: []corev1.VolumeMount{{
					Name:      scratchVolumeName,
					MountPath: ScratchDir,
				}},
			}},
		},
	}
	if place.RuntimeClass != "" {
		class := place.RuntimeClass
		pod.Spec.RuntimeClassName = &class
	}
	if _, err := d.api.CreatePod(ctx, pod); err != nil {
		bg := context.WithoutCancel(ctx)
		_ = d.api.DeletePod(bg, podName(id), metav1.DeleteOptions{})
		_ = d.api.DeletePVC(bg, scratchPVCName(id), metav1.DeleteOptions{})
		return runtime.Sandbox{}, fmt.Errorf("kubernetes: create: %w", err)
	}
	d.mu.Lock()
	d.boxes[id] = box{spec: spec, expires: expires}
	d.mu.Unlock()
	return runtime.Sandbox{ID: id, Tier: spec.Tier, Shape: shape, Expires: expires}, nil
}

const scratchVolumeName = "scratch"

func capabilityAdds() []corev1.Capability {
	return []corev1.Capability{
		"CHOWN", "DAC_OVERRIDE", "FOWNER", "FSETID", "KILL", "SETGID", "SETUID", "NET_BIND_SERVICE",
	}
}

func boolPtr(b bool) *bool { return &b }

// Pause freezes the sandbox workload and keeps the Pod and its scratch volume,
// so the files stay readable while the sandbox holds no CPU.
func (d *Driver) Pause(ctx context.Context, id string) error {
	id, _, ok := d.live(id)
	if !ok {
		return runtime.ErrNotFound
	}
	if _, err := d.api.GetPod(ctx, podName(id)); err != nil {
		if apierrors.IsNotFound(err) {
			d.forget(id)
			return runtime.ErrNotFound
		}
		return fmt.Errorf("kubernetes: pause: %w", err)
	}
	if err := d.freezeSandbox(ctx, id); err != nil {
		return err
	}
	d.mu.Lock()
	if b, ok := d.boxes[id]; ok {
		b.paused = true
		d.boxes[id] = b
	}
	d.mu.Unlock()
	return nil
}

func (d *Driver) freezeSandbox(ctx context.Context, id string) error {
	runCtx, cancel := context.WithTimeout(ctx, pauseTimeout)
	defer cancel()
	err := d.api.Exec(runCtx, podName(id), []string{"kill", "-STOP", "-1"}, nil, nil, nil)
	if runCtx.Err() != nil {
		return fmt.Errorf("kubernetes: pause: freeze: %w", runCtx.Err())
	}
	if err != nil {
		var exit remotecommandExit
		if errors.As(err, &exit) && exit.ExitStatus() != 0 {
			return fmt.Errorf("kubernetes: pause: freeze: exit status %d", exit.ExitStatus())
		}
		return fmt.Errorf("kubernetes: pause: freeze: %w", err)
	}
	return nil
}

// Destroy deletes the Pod.
func (d *Driver) Destroy(ctx context.Context, id string) error {
	id, _, ok := d.live(id)
	if !ok {
		return runtime.ErrNotFound
	}
	if err := d.remove(ctx, id); err != nil {
		return err
	}
	d.forget(id)
	return nil
}

// Sweep removes expired sandbox Pods and idle code editors, and returns how
// many it removed.
func (d *Driver) Sweep(ctx context.Context) (int, error) {
	n, err := d.sweepExpiredSandboxes(ctx)
	if err != nil {
		return n, err
	}
	idle, err := d.sweepIdleEditors(ctx)
	return n + idle, err
}

func (d *Driver) sweepExpiredSandboxes(ctx context.Context) (int, error) {
	req, err := labels.NewRequirement(labelSandbox, selection.Exists, nil)
	if err != nil {
		return 0, err
	}
	sel := labels.NewSelector().Add(*req)
	list, err := d.api.ListPods(ctx, metav1.ListOptions{LabelSelector: sel.String()})
	if err != nil {
		return 0, fmt.Errorf("kubernetes: list: %w", err)
	}
	now := d.now().UTC()
	removed := 0
	var errs []error
	for _, pod := range list.Items {
		if pod.Labels[labelEditor] == "1" {
			continue
		}
		id := pod.Labels[labelSandbox]
		if _, err := uuid.Parse(id); err != nil {
			continue
		}
		if expires, err := time.Parse(time.RFC3339Nano, pod.Labels[labelExpires]); err == nil && now.Before(expires) {
			continue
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

// Egress returns the allow-list and credentials of a live, unpaused sandbox.
// An editor egress id allows only GalleryHost while that sandbox's editor is
// running.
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

// Authenticate fails closed until Kubernetes sandbox identity is implemented.
func (d *Driver) Authenticate(netip.Addr, []byte) (egress.Principal, bool) {
	return egress.Principal{}, false
}

// Acquire fails closed until Kubernetes request leases are implemented.
func (d *Driver) Acquire(string, uint64) (func(), context.Context, bool) {
	return nil, context.Background(), false
}

// ParseProxyURL checks raw is an http or https URL with a host and no user,
// path, query or fragment, so the driver can add the editor egress id as the
// user.
func ParseProxyURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return nil, fmt.Errorf("kubernetes: proxy URL %q must be http(s)://host[:port]", raw)
	}
	return &url.URL{Scheme: u.Scheme, Host: u.Host}, nil
}

// proxyEnv points every common proxy variable at the egress proxy, with user
// as the Basic user name the proxy reads.
func (d *Driver) proxyEnv(user string) []corev1.EnvVar {
	u := *d.proxy
	u.User = url.UserPassword(user, "")
	v := u.String()
	var out []corev1.EnvVar
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY"} {
		out = append(out,
			corev1.EnvVar{Name: k, Value: v},
			corev1.EnvVar{Name: strings.ToLower(k), Value: v},
		)
	}
	return out
}

// PTY is not built in the Kubernetes driver.
func (d *Driver) PTY(context.Context, string, runtime.Size) (io.ReadWriteCloser, error) {
	return nil, runtime.ErrUnsupported
}

// Expose is not built in the Kubernetes driver.
func (d *Driver) Expose(context.Context, string, int) (runtime.Endpoint, error) {
	return runtime.Endpoint{}, runtime.ErrUnsupported
}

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
		return id, box{}, false
	}
	return id, b, true
}

func (d *Driver) forget(id string) {
	d.mu.Lock()
	delete(d.boxes, id)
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
			continue
		}
		count++
	}
	return count
}

func (d *Driver) remove(ctx context.Context, id string) error {
	if err := d.removeEditor(ctx, id); err != nil {
		return err
	}
	err := d.api.DeletePod(ctx, podName(id), metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("kubernetes: delete: %w", err)
	}
	err = d.api.DeletePVC(ctx, scratchPVCName(id), metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("kubernetes: delete scratch pvc: %w", err)
	}
	return nil
}

func podName(id string) string { return namePrefix + id }
