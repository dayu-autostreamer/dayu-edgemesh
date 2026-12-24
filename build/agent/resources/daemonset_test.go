package resources_test

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/yaml"
	scheduling "k8s.io/component-helpers/scheduling/corev1"
	"k8s.io/component-helpers/scheduling/corev1/nodeaffinity"
)

const (
	roleLabel    = "edgemesh.kubeedge.io/role"
	controlPlane = "node-role.kubernetes.io/control-plane"
	master       = "node-role.kubernetes.io/master"
)

type agents map[string]appsv1.DaemonSet

func checkAgents(t *testing.T, manifest []byte, cloudCPU, edgeCPU string) agents {
	t.Helper()
	limits := map[string]string{"cloud": cloudCPU, "edge": edgeCPU}
	sets := agents{}
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(manifest), 4096)
	for {
		var ds appsv1.DaemonSet
		if err := decoder.Decode(&ds); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		pod := ds.Spec.Template
		role := pod.Labels[roleLabel]
		if _, exists := sets[role]; exists || limits[role] == "" || ds.Name != "edgemesh-agent-"+role {
			t.Fatalf("unexpected or duplicate agent %q for role %q", ds.Name, role)
		}
		if pod.Labels["k8s-app"] != "kubeedge" || pod.Labels["kubeedge"] != "edgemesh-agent" ||
			!pod.Spec.HostNetwork || pod.Spec.ServiceAccountName != "edgemesh-agent" || len(pod.Spec.Containers) != 1 {
			t.Fatalf("%s lost agent discovery labels or runtime settings", ds.Name)
		}
		r := pod.Spec.Containers[0].Resources
		if r.Limits.Cpu().String() != limits[role] || r.Requests.Cpu().MilliValue() != 500 ||
			r.Limits.Memory().String() != "256Mi" || r.Requests.Memory().String() != "128Mi" {
			t.Fatalf("%s unexpected resources: %v", ds.Name, r)
		}
		if pod.Spec.Affinity == nil || pod.Spec.Affinity.NodeAffinity == nil || pod.Spec.Affinity.PodAntiAffinity == nil {
			t.Fatalf("%s lost its node affinity or host exclusion", ds.Name)
		}
		required := pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
		if required == nil || len(required.NodeSelectorTerms) == 0 {
			t.Fatalf("%s has no valid required node selector", ds.Name)
		}
		sets[role] = ds
	}
	if len(sets) != 2 {
		t.Fatalf("got %d agent DaemonSets", len(sets))
	}
	for role, ds := range sets {
		// A replacement must wait for an agent from either role or the legacy DaemonSet.
		anti := ds.Spec.Template.Spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution
		if len(anti) == 0 || anti[0].TopologyKey != v1.LabelHostname || len(anti[0].Namespaces) != 0 || anti[0].NamespaceSelector != nil {
			t.Fatalf("%s lacks same-namespace host exclusion", ds.Name)
		}
		blocked, err := metav1.LabelSelectorAsSelector(anti[0].LabelSelector)
		if err != nil || !blocked.Matches(labels.Set{"k8s-app": "kubeedge", "kubeedge": "edgemesh-agent"}) ||
			blocked.Matches(labels.Set{"k8s-app": "kubeedge"}) {
			t.Fatalf("%s invalid host exclusion: %v", ds.Name, anti[0])
		}
		selector, err := metav1.LabelSelectorAsSelector(ds.Spec.Selector)
		if err != nil {
			t.Fatal(err)
		}
		for other, peer := range sets {
			podLabels := labels.Set(peer.Spec.Template.Labels)
			if !blocked.Matches(podLabels) || selector.Matches(podLabels) != (role == other) {
				t.Fatalf("%s selector does not isolate its own pods", ds.Name)
			}
		}
	}
	return sets
}

func (sets agents) checkNode(t *testing.T, name string, keys []string, want string) {
	t.Helper()
	node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{}}}
	for _, k := range keys {
		node.Labels[k] = ""
	}
	for role, ds := range sets {
		pod := &v1.Pod{Spec: ds.Spec.Template.Spec}
		match, err := nodeaffinity.GetRequiredNodeAffinity(pod).Match(node)
		if err != nil || match != (role == want) {
			t.Fatalf("%s on %s %v: matches=%v err=%v, want only %q", ds.Name, name, keys, match, err, want)
		}
	}
}

func checkDefaultPlacement(t *testing.T, raw []byte) {
	t.Helper()
	sets := checkAgents(t, raw, "4", "1")
	for role, ds := range sets {
		tolerations := ds.Spec.Template.Spec.Tolerations
		for _, key := range []string{controlPlane, master, "other"} {
			taint := &v1.Taint{Key: key, Effect: v1.TaintEffectNoSchedule}
			if scheduling.TolerationsTolerateTaint(tolerations, taint) != (role == "cloud" && key != "other") {
				t.Errorf("%s has incorrect tolerations for %s", ds.Name, key)
			}
		}
	}
	sets.checkNode(t, "worker", nil, "edge")
	sets.checkNode(t, "edge", []string{"node-role.kubernetes.io/edge"}, "edge")
	sets.checkNode(t, "cloud", []string{controlPlane}, "cloud")
	sets.checkNode(t, "legacy", []string{master}, "cloud")
	sets.checkNode(t, "dual", []string{master, controlPlane, "node-role.kubernetes.io/edge"}, "cloud")
}

func TestAgentDaemonSets(t *testing.T) {
	raw, err := os.ReadFile("05-daemonset.yaml")
	if err != nil {
		t.Fatal(err)
	}
	checkDefaultPlacement(t, raw)
}

func TestHelmAgentDaemonSets(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("Helm is required to render agent templates")
	}
	render := func(values string) []byte {
		cmd := exec.Command("helm", "template", "edgemesh", "../../helm/edgemesh", "-n", "kubeedge",
			"--show-only", "charts/agent/templates/05-daemonset.yaml", "-f", "-")
		cmd.Stdin = strings.NewReader(values)
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	checkDefaultPlacement(t, render(""))
	const required = "agent:\n  affinity:\n    nodeAffinity:\n      requiredDuringSchedulingIgnoredDuringExecution: "
	checkDefaultPlacement(t, render(required+"null"))
	empty := checkAgents(t, render(required+"{nodeSelectorTerms: [{}]}"), "4", "1")
	empty.checkNode(t, "cloud", []string{controlPlane}, "")
	empty.checkNode(t, "worker", nil, "")
	raw := render(`
agent:
  cloudCpuLimit: 3500m
  resources:
    limits:
      cpu: 750m
  nodeSelector:
    pool: ""
  tolerations:
  - {key: pool, operator: Exists}
  affinity:
    podAntiAffinity:
      requiredDuringSchedulingIgnoredDuringExecution:
      - topologyKey: kubernetes.io/hostname
        labelSelector:
          matchLabels: {component: isolated}
    nodeAffinity:
      requiredDuringSchedulingIgnoredDuringExecution:
        nodeSelectorTerms:
        - matchExpressions:
          - {key: selected, operator: Exists}
        - matchFields:
          - {key: metadata.name, operator: In, values: [special]}
        - {}
`)
	sets := checkAgents(t, raw, "3500m", "750m")
	for _, ds := range sets {
		spec := ds.Spec.Template.Spec
		if !scheduling.TolerationsTolerateTaint(spec.Tolerations, &v1.Taint{Key: "pool", Effect: v1.TaintEffectNoSchedule}) ||
			len(spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution) != 2 {
			t.Fatalf("%s dropped a supplied scheduling constraint", ds.Name)
		}
	}
	sets.checkNode(t, "node", []string{"pool", "selected", master}, "cloud")
	sets.checkNode(t, "special", []string{"pool", controlPlane}, "cloud")
	sets.checkNode(t, "special", []string{"pool"}, "edge")
	sets.checkNode(t, "node", []string{"pool", "selected"}, "edge")
	sets.checkNode(t, "node", []string{"pool", master}, "")
	sets.checkNode(t, "node", []string{"pool"}, "")
	sets.checkNode(t, "special", []string{controlPlane}, "")
}
