// Package deploy checks deploy/kubernetes for internal consistency: every manifest parses, is in the
// idp-cmi namespace, references Secrets and ConfigMaps that exist, mounts what its file settings
// point at, is hardened, and the network policy is default-deny with the API reachable on its port
// only and the worker on none but the metrics'. No cluster is involved.
package deploy

import (
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const dir = "../../deploy/kubernetes"

type doc = map[string]any

func load(t *testing.T, name string) []doc {
	t.Helper()
	f, err := os.Open(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	dec := yaml.NewDecoder(f)
	var out []doc
	for {
		var d doc
		if err := dec.Decode(&d); errors.Is(err, io.EOF) {
			return out
		} else if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if d != nil {
			out = append(out, d)
		}
	}
}

func get(d any, path ...string) any {
	for _, p := range path {
		m, ok := d.(doc)
		if !ok {
			return nil
		}
		d = m[p]
	}
	return d
}

func str(d any, path ...string) string { s, _ := get(d, path...).(string); return s }

func list(d any, path ...string) []any { l, _ := get(d, path...).([]any); return l }

func name(d doc) string { return str(d, "kind") + "/" + str(d, "metadata", "name") }

type manifests struct {
	docs       []doc
	configMaps map[string]doc
	secrets    map[string]map[string]bool
	byKind     map[string][]doc
}

func loadAll(t *testing.T) *manifests {
	t.Helper()
	k := load(t, "kustomization.yaml")[0]
	m := &manifests{configMaps: map[string]doc{}, secrets: map[string]map[string]bool{}, byKind: map[string][]doc{}}
	for _, r := range list(k, "resources") {
		if r.(string) == "secrets.example.yaml" {
			t.Fatal("placeholder secrets must not be applied")
		}
		for _, d := range load(t, r.(string)) {
			m.docs = append(m.docs, d)
			m.byKind[str(d, "kind")] = append(m.byKind[str(d, "kind")], d)
			if str(d, "kind") == "ConfigMap" {
				m.configMaps[str(d, "metadata", "name")] = d
			}
		}
	}
	for _, s := range load(t, "secrets.example.yaml") {
		keys := map[string]bool{}
		for k := range get(s, "stringData").(doc) {
			keys[k] = true
		}
		m.secrets[str(s, "metadata", "name")] = keys
	}
	if len(m.docs) < 8 || str(k, "namespace") != "idp-cmi" {
		t.Fatalf("%d documents, namespace %q", len(m.docs), str(k, "namespace"))
	}
	return m
}

func TestEveryManifestIsNamedAndNamespaced(t *testing.T) {
	m := loadAll(t)
	for _, d := range m.docs {
		if str(d, "apiVersion") == "" || str(d, "kind") == "" || str(d, "metadata", "name") == "" {
			t.Errorf("incomplete object: %v", d)
		}
		if str(d, "kind") != "Namespace" && str(d, "metadata", "namespace") != "idp-cmi" {
			t.Errorf("%s: namespace %q", name(d), str(d, "metadata", "namespace"))
		}
	}
	if str(m.byKind["Namespace"][0], "metadata", "labels", "pod-security.kubernetes.io/enforce") != "restricted" {
		t.Error("namespace does not enforce the restricted pod security standard")
	}
}

// environment is a container's plain environment as the kubelet makes it: the ConfigMaps of envFrom, then its own env over them.
func (m *manifests) environment(c any) map[string]string {
	out := map[string]string{}
	for _, ef := range list(c, "envFrom") {
		data, _ := get(m.configMaps[str(ef, "configMapRef", "name")], "data").(doc)
		for k, v := range data {
			out[k], _ = v.(string)
		}
	}
	for _, e := range list(c, "env") {
		out[str(e, "name")] = str(e, "value")
	}
	return out
}

// deployment is the Deployment of that name and its one container.
func (m *manifests) deployment(t *testing.T, name string) (d, container doc) {
	t.Helper()
	for _, x := range m.byKind["Deployment"] {
		if str(x, "metadata", "name") == name {
			cs := list(podSpec(x), "containers")
			if len(cs) != 1 {
				t.Fatalf("%s has %d containers", name, len(cs))
			}
			return x, cs[0].(doc)
		}
	}
	t.Fatalf("no Deployment %s", name)
	return nil, nil
}

func podSpec(d doc) doc {
	spec, _ := get(d, "spec", "template", "spec").(doc)
	return spec
}

func TestWorkloadsAreHardenedAndWired(t *testing.T) {
	m := loadAll(t)
	for _, d := range append(m.byKind["Deployment"], m.byKind["Job"]...) {
		spec := podSpec(d)
		if spec == nil {
			t.Fatalf("%s: no pod spec", name(d))
		}
		if v, _ := spec["automountServiceAccountToken"].(bool); v || spec["automountServiceAccountToken"] == nil {
			t.Errorf("%s: service account token must not be mounted", name(d))
		}
		if v, _ := get(spec, "securityContext", "runAsNonRoot").(bool); !v {
			t.Errorf("%s: runAsNonRoot", name(d))
		}
		if str(spec, "securityContext", "seccompProfile", "type") != "RuntimeDefault" {
			t.Errorf("%s: seccomp", name(d))
		}
		volumes := map[string]doc{}
		for _, v := range list(spec, "volumes") {
			vol := v.(doc)
			volumes[str(vol, "name")] = vol
			if sec := get(vol, "secret"); sec != nil {
				if m.secrets[str(sec, "secretName")] == nil {
					t.Errorf("%s: volume %s references unknown Secret %s", name(d), str(vol, "name"), str(sec, "secretName"))
				}
			}
			if cm := get(vol, "configMap"); cm != nil && m.configMaps[str(cm, "name")] == nil {
				t.Errorf("%s: volume %s references unknown ConfigMap %s", name(d), str(vol, "name"), str(cm, "name"))
			}
		}
		for _, c := range list(spec, "containers") {
			c := c.(doc)
			cn := name(d) + "/" + str(c, "name")
			if str(c, "image") != "idp-cmi" {
				t.Errorf("%s: image %q is not overridden through kustomization images", cn, str(c, "image"))
			}
			sc := get(c, "securityContext")
			if v, _ := get(sc, "allowPrivilegeEscalation").(bool); v || get(sc, "allowPrivilegeEscalation") == nil {
				t.Errorf("%s: allowPrivilegeEscalation", cn)
			}
			if v, _ := get(sc, "readOnlyRootFilesystem").(bool); !v {
				t.Errorf("%s: readOnlyRootFilesystem", cn)
			}
			if drops := list(sc, "capabilities", "drop"); len(drops) != 1 || drops[0] != "ALL" {
				t.Errorf("%s: capabilities not dropped", cn)
			}
			if get(c, "resources", "limits") == nil {
				t.Errorf("%s: no resource limits", cn)
			}
			if str(d, "kind") == "Deployment" && (get(c, "readinessProbe") == nil || get(c, "livenessProbe") == nil) {
				t.Errorf("%s: probes missing", cn)
			}
			mounts := map[string]string{}
			for _, vm := range list(c, "volumeMounts") {
				if volumes[str(vm, "name")] == nil {
					t.Errorf("%s: mount of unknown volume %s", cn, str(vm, "name"))
				}
				mounts[str(vm, "mountPath")] = str(vm, "name")
			}
			for _, e := range list(c, "env") {
				if ref := get(e, "valueFrom", "secretKeyRef"); ref != nil {
					if !m.secrets[str(ref, "name")][str(ref, "key")] {
						t.Errorf("%s: env %s references Secret %s key %s, not in secrets.example.yaml", cn, str(e, "name"), str(ref, "name"), str(ref, "key"))
					}
				}
			}
			for _, ef := range list(c, "envFrom") {
				if n := str(ef, "configMapRef", "name"); m.configMaps[n] == nil {
					t.Errorf("%s: envFrom unknown ConfigMap %s", cn, n)
				}
			}
			// what the container is given in the end: a file it is told of is mounted, and one it does not get is not named (set to "")
			for k, v := range m.environment(c) {
				if v == "" || !strings.HasSuffix(k, "_FILE") && k != "IDP_CMI_CONFIG" {
					continue
				}
				if _, ok := mounts[filepath.Dir(v)]; !ok {
					t.Errorf("%s: %s=%s is not under a volume mount", cn, k, v)
				}
			}
		}
	}
	// the model file references credential files under mounted secret volumes only
	cfg := str(m.configMaps["idp-cmi-config"], "data", "cmi.yaml")
	for _, line := range strings.Split(cfg, "\n") {
		line = strings.TrimSpace(line)
		for _, key := range []string{"apiKeyFile:", "clientSecretFile:", "caFile:"} {
			if strings.HasPrefix(line, key) {
				path := strings.TrimSpace(strings.TrimPrefix(line, key))
				if !strings.HasPrefix(path, "/etc/idp/") {
					t.Errorf("model file references %s outside /etc/idp", path)
				}
			}
		}
	}
	if strings.Contains(cfg, "apiKey:") && !strings.Contains(cfg, "apiKeyFile:") || strings.Contains(cfg, "clientSecret:") && !strings.Contains(cfg, "clientSecretFile:") {
		t.Error("model ConfigMap carries an inline secret")
	}
}

func TestServicesAndPoliciesMatchWorkloads(t *testing.T) {
	m := loadAll(t)
	for _, s := range m.byKind["Service"] {
		sel, _ := get(s, "spec", "selector").(doc)
		found := false
		for _, d := range m.byKind["Deployment"] {
			labels, _ := get(d, "spec", "template", "metadata", "labels").(doc)
			ok := len(sel) > 0
			for k, v := range sel {
				if labels[k] != v {
					ok = false
				}
			}
			found = found || ok
		}
		if !found {
			t.Errorf("%s selects no Deployment", name(s))
		}
	}
	// default deny, and one policy for each Deployment, by its own component label
	denyAll := false
	ingress := map[string][]int{} // the ports each component's policy opens
	for _, p := range m.byKind["NetworkPolicy"] {
		sel, _ := get(p, "spec", "podSelector").(doc)
		if len(sel) == 0 {
			denyAll = denyAll || len(list(p, "spec", "policyTypes")) == 2
			continue
		}
		comp := str(sel, "matchLabels", "app.kubernetes.io/component")
		if comp == "" {
			t.Errorf("%s selects %v, not a component", name(p), sel)
		}
		ports := ingress[comp]
		if ports == nil {
			ports = []int{}
		}
		for _, rule := range list(p, "spec", "ingress") {
			if len(list(rule, "from")) == 0 || len(list(rule, "ports")) == 0 {
				t.Errorf("%s: an ingress rule for everyone or for every port", name(p))
			}
			for _, port := range list(rule, "ports") {
				n, _ := get(port, "port").(int)
				ports = append(ports, n)
			}
		}
		ingress[comp] = ports
	}
	if !denyAll {
		t.Error("no default-deny policy")
	}
	for comp, want := range map[string][]int{"cmi": {8550, 9565}, "cmi-worker": {9565}, "migrate": {}} {
		if got, ok := ingress[comp]; !ok || !slices.Equal(got, want) {
			t.Errorf("the policy of %s opens %v (there is one: %v), want %v", comp, got, ok, want)
		}
	}
	for _, d := range m.byKind["Deployment"] {
		if _, ok := ingress[str(d, "spec", "template", "metadata", "labels", "app.kubernetes.io/component")]; !ok {
			t.Errorf("%s has no NetworkPolicy", name(d))
		}
	}
}

// ADR-0001 D97, D98: the service is deployed in its two forms, and each Deployment is the one it says it is.
func TestTheTwoFormsAreDeployedApart(t *testing.T) {
	m := loadAll(t)
	if n := len(m.byKind["Deployment"]); n != 2 {
		t.Errorf("%d Deployments, want 2", n)
	}
	probe := func(c doc, which string) string {
		g := get(c, which, "httpGet")
		return str(g, "path") + " " + str(g, "port") + " " + str(g, "scheme")
	}
	for _, w := range []struct {
		deployment, component, form, probes string
		replicas                            int
		ports                               map[string]int
	}{
		{"idp-cmi", "cmi", "api", "api HTTPS", 2, map[string]int{"api": 8550, "metrics": 9565}},
		// plain http, and no scheme: the platform's overlays replace the scheme of the API's probes. The file endpoint's port is the overlay's to declare
		{"idp-cmi-worker", "cmi-worker", "worker", "metrics ", 1, map[string]int{"metrics": 9565}},
	} {
		d, c := m.deployment(t, w.deployment)
		cmd := list(c, "command")
		if len(cmd) != 2 || cmd[0] != "/usr/local/bin/idp-cmi" || cmd[1] != w.form {
			t.Errorf("%s runs %v, want the form %s", w.deployment, cmd, w.form)
		}
		if n, _ := get(d, "spec", "replicas").(int); n != w.replicas {
			t.Errorf("%s: %d replicas, want %d", w.deployment, n, w.replicas)
		}
		for _, path := range [][]string{{"spec", "selector", "matchLabels"}, {"spec", "template", "metadata", "labels"}} {
			if got := str(get(d, path...), "app.kubernetes.io/component"); got != w.component {
				t.Errorf("%s: %s has component %q, want %q", w.deployment, strings.Join(path, "."), got, w.component)
			}
		}
		if got := probe(c, "readinessProbe"); got != "/readyz "+w.probes {
			t.Errorf("%s: readiness %q", w.deployment, got)
		}
		if got := probe(c, "livenessProbe"); got != "/healthz "+w.probes {
			t.Errorf("%s: liveness %q", w.deployment, got)
		}
		ports := map[string]int{}
		for _, p := range list(c, "ports") {
			ports[str(p, "name")], _ = get(p, "containerPort").(int)
		}
		if !maps.Equal(ports, w.ports) {
			t.Errorf("%s: ports %v, want %v", w.deployment, ports, w.ports)
		}
	}
	// the Service is the API's
	for _, s := range m.byKind["Service"] {
		if got := str(s, "spec", "selector", "app.kubernetes.io/component"); got != "cmi" {
			t.Errorf("%s selects %q", name(s), got)
		}
	}
	// the worker is not given what it does not read: the server's private key and the CA of the IdP
	worker, _ := m.deployment(t, "idp-cmi-worker")
	for _, v := range list(podSpec(worker), "volumes") {
		if s := str(v, "secret", "secretName"); s == "idp-cmi-tls" || s == "idp-cmi-identity-ca" {
			t.Errorf("the worker mounts %s", s)
		}
	}
}

// The memory each form is given and the memory it is told to stay under (the budgets are in the ADR, D81): a pod of 1.5 GiB, the Go runtime
// held to 1300 MiB, and the import's two budgets written out where they are used, the upload's at the API and the jobs' at the worker.
func TestTheFormsAreSizedForImports(t *testing.T) {
	m := loadAll(t)
	const upload, memory = "IDP_CMI_IMPORT_UPLOAD_BYTES", "IDP_CMI_IMPORT_MEMORY_BYTES"
	for deployment, want := range map[string]map[string]string{
		"idp-cmi":        {upload: "268435456", memory: "", "GOMEMLIMIT": "1300MiB"},
		"idp-cmi-worker": {upload: "", memory: "536870912", "GOMEMLIMIT": "1300MiB"},
	} {
		_, c := m.deployment(t, deployment)
		if got := str(c, "resources", "limits", "memory"); got != "1.5Gi" {
			t.Errorf("%s: memory limit %q", deployment, got)
		}
		env := m.environment(c)
		for k, v := range want {
			if env[k] != v {
				t.Errorf("%s: %s=%q, want %q", deployment, k, env[k], v)
			}
		}
		if env["IDP_CMI_TEMP_DIR"] != "/var/cache/idp-cmi" {
			t.Errorf("%s: IDP_CMI_TEMP_DIR=%q", deployment, env["IDP_CMI_TEMP_DIR"])
		}
	}
}
