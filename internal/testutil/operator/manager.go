package operator

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/discovery"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	secretsv1alpha1 "github.com/Infisical/infisical/k8-operator/api/v1alpha1"
	secretsv1beta1 "github.com/Infisical/infisical/k8-operator/api/v1beta1"
)

const (
	helmReleaseName = "infisical-e2e"
	helmNamespace   = "infisical-operator-system"
	testImage       = "infisical/kubernetes-operator:e2e-test"
)

// KindNetwork is the Docker network Kind nodes run on. The Infisical API must be
// started on it so pods can reach it by container IP.
const KindNetwork = "kind"

type Manager struct {
	client          client.Client
	inClusterAPIURL string
}

func (m *Manager) Client() client.Client   { return m.client }
func (m *Manager) InClusterAPIURL() string { return m.inClusterAPIURL }

func (m *Manager) Stop() {
	cmd := exec.Command("helm", "uninstall", helmReleaseName, "--namespace", helmNamespace, "--wait")
	if out, err := cmd.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "helm uninstall (cleanup): %s: %v\n", out, err)
	}
}

type InstallOpts struct {
	HostAPIURL               string
	APIContainerID           string // Container running the Infisical API. It must be on KindNetwork so pods can reach it directly.
	APIContainerPort         string // Port the API listens on inside its container.
	DefaultConnection        bool   // If true, install a default InfisicalConnection in the operator namespace
	DefaultConnectionAddress string // Address for the default InfisicalConnection. The host is replaced with the in-cluster API address; the path is preserved. If empty, defaults to the in-cluster API URL.

	// MaxConcurrency sets the chart value of the same name. Defaults to 1.
	MaxConcurrency int
}

func Install(opts InstallOpts) (*Manager, error) {
	root := projectRoot()
	chartPath := filepath.Join(root, "helm-charts", "secrets-operator")

	// Remove any pre-existing CRDs so Helm can manage them cleanly.
	_ = runDir(root, "make", "uninstall", "ignore-not-found=true")

	// Pods reach the API by its container IP on the Kind network. Going through the
	// host's port mapping via the network gateway only works when Docker runs natively
	// on Linux, and attaching a second network to the container breaks its published
	// port on Linux, so the API is started on the Kind network directly.
	apiIP, err := containerIPv4(KindNetwork, opts.APIContainerID)
	if err != nil {
		return nil, fmt.Errorf("get API container IP on kind network: %w", err)
	}
	apiHost := net.JoinHostPort(apiIP, opts.APIContainerPort)
	inClusterURL := "http://" + apiHost

	if err := waitForAPI(opts.HostAPIURL, 60*time.Second); err != nil {
		return nil, fmt.Errorf("API not ready: %w", err)
	}

	valuesFile, err := os.CreateTemp("", "e2e-helm-values-*.yaml")
	if err != nil {
		return nil, fmt.Errorf("create temp values file: %w", err)
	}
	defer os.Remove(valuesFile.Name())

	connAddress := inClusterURL
	if opts.DefaultConnectionAddress != "" {
		connURL, err := url.Parse(opts.DefaultConnectionAddress)
		if err != nil {
			return nil, fmt.Errorf("parse default connection address: %w", err)
		}
		connURL.Host = apiHost
		connAddress = connURL.String()
	}

	valuesContent := fmt.Sprintf(`hostAPI: %q
controllerManager:
  manager:
    image:
      repository: infisical/kubernetes-operator
      tag: e2e-test
    args:
    - --metrics-bind-address=:8443
    - --health-probe-bind-address=:8081
maxConcurrency: %d
defaultInfisicalConnection:
  enabled: %t
  address: %q
`, inClusterURL, max(opts.MaxConcurrency, 1), opts.DefaultConnection, connAddress)

	if _, err := valuesFile.WriteString(valuesContent); err != nil {
		return nil, fmt.Errorf("write values file: %w", err)
	}
	valuesFile.Close()

	if err := run("helm", "upgrade", "--install", helmReleaseName, chartPath,
		"--namespace", helmNamespace,
		"--create-namespace",
		"--values", valuesFile.Name(),
		"--wait",
		"--timeout", "120s",
	); err != nil {
		return nil, fmt.Errorf("helm install: %w", err)
	}

	if err := waitForCRDs(30*time.Second, []string{
		"infisicalconnections.secrets.infisical.com",
		"infisicalauths.secrets.infisical.com",
		"infisicalstaticsecrets.secrets.infisical.com",
		"infisicalstaticsecretpushes.secrets.infisical.com",
		"infisicaldynamicsecretleases.secrets.infisical.com",
	}); err != nil {
		return nil, fmt.Errorf("wait for CRDs: %w", err)
	}

	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(secretsv1alpha1.AddToScheme(scheme))
	utilruntime.Must(secretsv1beta1.AddToScheme(scheme))

	k8sClient, err := client.New(ctrl.GetConfigOrDie(), client.Options{Scheme: scheme})
	if err != nil {
		return nil, fmt.Errorf("create k8s client: %w", err)
	}

	return &Manager{
		client:          k8sClient,
		inClusterAPIURL: inClusterURL,
	}, nil
}

// SetNamespaceIsolation restarts the operator with namespaceIsolation set to enabled. The
// e2e install has no leader election, so the running operator is stopped first: during a
// rolling update the old pod would keep reconciling with the old setting.
func (m *Manager) SetNamespaceIsolation(enabled bool) error {
	if err := run("kubectl", "scale", "deployment",
		"--namespace", helmNamespace,
		"--selector", "control-plane=controller-manager",
		"--replicas=0",
	); err != nil {
		return fmt.Errorf("stop the operator: %w", err)
	}
	if err := m.waitForOperatorPods(func(pods []corev1.Pod) bool { return len(pods) == 0 }); err != nil {
		return fmt.Errorf("stop the operator: %w", err)
	}

	// Also brings the deployment back to its replica count from the chart.
	chartPath := filepath.Join(projectRoot(), "helm-charts", "secrets-operator")
	if err := run("helm", "upgrade", helmReleaseName, chartPath,
		"--namespace", helmNamespace,
		"--reuse-values",
		"--set", fmt.Sprintf("namespaceIsolation=%t", enabled),
		"--wait",
		"--timeout", "120s",
	); err != nil {
		return fmt.Errorf("helm upgrade: %w", err)
	}

	return m.waitForOperatorPods(func(pods []corev1.Pod) bool {
		if len(pods) != 1 || len(pods[0].Spec.Containers) == 0 {
			return false
		}
		ready := slices.ContainsFunc(pods[0].Status.Conditions, func(c corev1.PodCondition) bool {
			return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
		})
		return ready && slices.Contains(pods[0].Spec.Containers[0].Args, "--namespace-isolation") == enabled
	})
}

// waitForOperatorPods waits until the operator pods satisfy done.
func (m *Manager) waitForOperatorPods(done func([]corev1.Pod) bool) error {
	deadline := time.Now().Add(120 * time.Second)
	for {
		var pods corev1.PodList
		err := m.client.List(context.Background(), &pods,
			client.InNamespace(helmNamespace),
			client.MatchingLabels{"control-plane": "controller-manager"},
		)
		if err == nil && done(pods.Items) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for the operator pods (last error: %v)", err)
		}
		time.Sleep(time.Second)
	}
}

func waitForAPI(baseURL string, timeout time.Duration) error {
	endpoint := baseURL + "/api/status"
	httpClient := &http.Client{Timeout: 5 * time.Second}
	deadline := time.Now().Add(timeout)

	for {
		resp, err := httpClient.Get(endpoint)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for %s (last error: %v)", endpoint, err)
		}
		time.Sleep(time.Second)
	}
}

func projectRoot() string {
	dir, _ := os.Getwd()
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			panic("could not find project root (go.mod)")
		}
		dir = parent
	}
}

func waitForCRDs(timeout time.Duration, crds []string) error {
	cfg := ctrl.GetConfigOrDie()
	disc, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return fmt.Errorf("create discovery client: %w", err)
	}

	deadline := time.Now().Add(timeout)
	for _, crd := range crds {
		for {
			resources, err := disc.ServerResourcesForGroupVersion("secrets.infisical.com/v1beta1")
			if err == nil {
				found := false
				for _, r := range resources.APIResources {
					if r.Name == strings.SplitN(crd, ".", 2)[0] {
						found = true
						break
					}
				}
				if found {
					break
				}
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("timed out waiting for CRD %q to be discoverable", crd)
			}
			time.Sleep(500 * time.Millisecond)
		}
	}
	return nil
}

func run(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func runDir(dir, name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func cmdOutput(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%s: %w", strings.TrimSpace(string(out)), err)
	}
	return strings.TrimSpace(string(out)), nil
}

// containerIPv4 returns the container's IPv4 address on the Docker network.
func containerIPv4(networkName, containerID string) (string, error) {
	format := fmt.Sprintf("{{with index .NetworkSettings.Networks %q}}{{.IPAddress}}{{end}}", networkName)
	ip, err := cmdOutput("docker", "inspect", containerID, "--format", format)
	if err != nil {
		return "", err
	}
	if net.ParseIP(ip).To4() == nil {
		return "", fmt.Errorf("container %s has no IPv4 address on network %q", containerID, networkName)
	}
	return ip, nil
}
