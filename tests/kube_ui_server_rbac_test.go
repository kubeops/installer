/*
Copyright AppsCode Inc. and Contributors

Licensed under the AppsCode Community License 1.0.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    https://github.com/appscode/licenses/raw/1.0.0/AppsCode-Community-1.0.0.md

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"bytes"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	rbac "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"
)

const licenseSecretName = "license-proxyserver-licenses"

// Test_KubeUIServerRBAC renders the kube-ui-server chart and checks that its
// service account is not granted more than the server needs.
func Test_KubeUIServerRBAC(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm not found in PATH")
	}
	dir, err := rootDir()
	if err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("helm", "template", "kube-ui-server", filepath.Join(dir, "charts", "kube-ui-server"),
		"--namespace", "kubeops",
		"--api-versions", "monitoring.coreos.com/v1/ServiceMonitor",
		"--api-versions", "admissionregistration.k8s.io/v1/ValidatingAdmissionPolicy",
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("helm template: %v: %s", err, stderr.String())
	}

	type object struct {
		Kind     string `json:"kind"`
		Type     string `json:"type"`
		Metadata struct {
			Name      string `json:"name"`
			Namespace string `json:"namespace"`
		} `json:"metadata"`
		Rules []rbac.PolicyRule `json:"rules"`
		Spec  struct {
			Endpoints []map[string]any `json:"endpoints"`
		} `json:"spec"`
	}

	kinds := map[string]bool{}
	for _, doc := range strings.Split(string(out), "\n---") {
		var obj object
		if err := yaml.Unmarshal([]byte(doc), &obj); err != nil {
			t.Fatalf("failed to parse rendered object: %v", err)
		}
		if obj.Kind == "" {
			continue
		}
		kinds[obj.Kind] = true
		name := obj.Kind + " " + obj.Metadata.Namespace + "/" + obj.Metadata.Name

		switch obj.Kind {
		case "ClusterRole", "Role":
			if obj.Kind == "ClusterRole" && obj.Metadata.Name != "kube-ui-server" {
				continue // user-facing roles, not bound to the server
			}
			if obj.Kind == "Role" && !strings.HasPrefix(obj.Metadata.Name, "kube-ui-server") {
				continue
			}
			for _, r := range obj.Rules {
				checkRule(t, name, obj.Kind, r)
			}
		case "Secret":
			if obj.Type == "kubernetes.io/service-account-token" {
				t.Errorf("%s: chart must not create a service account token Secret", name)
			}
		case "ServiceMonitor":
			for _, ep := range obj.Spec.Endpoints {
				for _, k := range []string{"authorization", "bearerTokenSecret", "bearerTokenFile"} {
					if _, ok := ep[k]; ok {
						t.Errorf("%s: endpoint %v must not send a token (%s)", name, ep["port"], k)
					}
				}
			}
		}
	}

	for _, k := range []string{"ClusterRole", "Role", "ServiceMonitor", "ValidatingAdmissionPolicy", "ValidatingAdmissionPolicyBinding"} {
		if !kinds[k] {
			t.Errorf("rendered chart has no %s", k)
		}
	}
}

func checkRule(t *testing.T, name, kind string, r rbac.PolicyRule) {
	t.Helper()
	readOnly := []string{"get", "list", "watch"}
	has := func(list []string, v string) bool { return slices.Contains(list, v) }
	writes := slices.DeleteFunc(slices.Clone(r.Verbs), func(v string) bool { return has(readOnly, v) })

	if has(r.Verbs, "*") && !onlyAppscodeGroups(r.APIGroups) {
		t.Errorf("%s: verb * outside the kube-ui-server API groups: %+v", name, r)
	}
	if (has(r.APIGroups, "*") || has(r.Resources, "*")) && len(writes) > 0 && !onlyAppscodeGroups(r.APIGroups) {
		t.Errorf("%s: wildcard rule grants %v: %+v", name, writes, r)
	}
	if has(r.Verbs, "impersonate") && has(r.Resources, "serviceaccounts") {
		t.Errorf("%s: must not impersonate service accounts: %+v", name, r)
	}
	if has(r.APIGroups, "") {
		for _, res := range r.Resources {
			switch res {
			case "secrets":
				for _, v := range writes {
					switch {
					case v == "create":
						// RBAC cannot limit create by name; the ValidatingAdmissionPolicy does.
					case v == "patch" && slices.Equal(r.ResourceNames, []string{licenseSecretName}):
					default:
						t.Errorf("%s: secrets %s must be limited to %s: %+v", name, v, licenseSecretName, r)
					}
				}
			case "configmaps", "pods":
				if kind == "ClusterRole" && len(writes) > 0 {
					t.Errorf("%s: %s writes must be namespaced: %+v", name, res, r)
				}
			case "pods/exec", "pods/attach", "pods/portforward", "serviceaccounts/token":
				t.Errorf("%s: must not grant %s: %+v", name, res, r)
			}
		}
	}
}

func onlyAppscodeGroups(groups []string) bool {
	for _, g := range groups {
		if !strings.HasSuffix(g, ".appscode.com") {
			return false
		}
	}
	return len(groups) > 0
}
