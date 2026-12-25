package kubernetes

import (
	"context"
	"fmt"
	"slices"
	"strings"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"
)

// Kild's rights come in two halves. The role "kild" holds what cannot be tied
// to a namespace: making namespaces, reading nodes and storage classes, and
// binding one named role. That one, "kild-environment", is everything else, and
// Kild binds it to itself only inside the namespaces it makes: it cannot read a
// secret, start a pod or open a shell anywhere else. RBAC cannot say "only
// namespaces that start with kild-", so an admission policy (Kubernetes 1.30)
// says it: without it, a stolen token could bind the role in kube-system. The
// same policy keeps Kild's namespaces on a pod security standard, because
// without one a Job there could be a privileged pod, and that is the node.
// The binding and the policy are named after the identity: two Kilds in one
// cluster would else replace each other's.
// (kubernetes.io/docs/concepts/security/rbac-good-practices)
const (
	roleCluster = "kild"
	roleInside  = "kild-environment"
)

func rule(group, resources, verbs string, names ...string) rbacv1.PolicyRule {
	return rbacv1.PolicyRule{APIGroups: []string{group}, Resources: strings.Fields(resources), Verbs: strings.Fields(verbs), ResourceNames: names}
}

var clusterRules = []rbacv1.PolicyRule{
	rule("", "namespaces", "get list create patch delete"),
	rule("", "nodes", "list"),
	rule("storage.k8s.io", "storageclasses", "get list"),
	rule("snapshot.storage.k8s.io", "volumesnapshotclasses", "get list"),
	rule(rbacv1.GroupName, "rolebindings", "create patch"),
	rule(rbacv1.GroupName, "clusterroles", "get bind", roleInside),
}

var insideRules = []rbacv1.PolicyRule{
	rule("batch", "jobs", "get list watch create patch delete"),
	rule("", "pods", "list watch patch delete"),
	rule("", "pods/log", "get"),
	rule("", "pods/exec pods/portforward", "get create"),
	rule("", "secrets", "get list create patch delete"),
	rule("", "services", "get list create patch"),
	rule("", "persistentvolumeclaims", "get list create update delete"),
	rule("", "events configmaps", "list"),
	rule("batch", "cronjobs", "list"),
	rule("apps", "deployments statefulsets daemonsets", "list"),
	rule("networking.k8s.io", "networkpolicies", "get create patch delete"),
	rule("networking.k8s.io", "ingresses", "list"),
	rule("snapshot.storage.k8s.io", "volumesnapshots", "get list create patch delete"),
	rule("metrics.k8s.io", "pods", "get list"),
}

// roleManifest is the ready-made answer to missing rights.
func (c Config) roleManifest(user string) string {
	role := func(name string, rules []rbacv1.PolicyRule) *rbacv1.ClusterRole {
		return &rbacv1.ClusterRole{TypeMeta: metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "ClusterRole"}, ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{labelManaged: managed}}, Rules: rules}
	}
	sub := rbacv1.Subject{Kind: "User", APIGroup: rbacv1.GroupName, Name: user}
	if ns, name, ok := serviceAccount(user); ok {
		sub = rbacv1.Subject{Kind: "ServiceAccount", Namespace: ns, Name: name}
	}
	var docs []string
	for _, o := range []any{role(roleCluster, clusterRules), role(roleInside, insideRules),
		&rbacv1.ClusterRoleBinding{TypeMeta: metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "ClusterRoleBinding"}, ObjectMeta: metav1.ObjectMeta{Name: bindingName(user), Labels: map[string]string{labelManaged: managed}},
			RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: roleCluster}, Subjects: []rbacv1.Subject{sub}}} {
		b, err := yaml.Marshal(o)
		if err != nil {
			return ""
		}
		docs = append(docs, strings.Replace(string(b), "  creationTimestamp: null\n", "", 1))
	}
	return strings.Join(append(docs, c.policyManifest(user)), "---\n")
}

// policyManifest keeps every expression in a folded block: ": " and " #" mean something else in plain YAML.
func (c Config) policyManifest(user string) string {
	return fmt.Sprintf(`apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: %[6]s
  labels: {%[4]s: kild}
spec:
  failurePolicy: Fail
  matchConstraints:
    resourceRules:
    - apiGroups: [""]
      apiVersions: ["v1"]
      operations: ["CREATE", "UPDATE", "DELETE"]
      resources: ["namespaces"]
    - apiGroups: ["rbac.authorization.k8s.io"]
      apiVersions: ["v1"]
      operations: ["CREATE", "UPDATE", "DELETE"]
      resources: ["rolebindings"]
  matchConditions:
  - name: only-kild
    expression: >-
      request.userInfo.username == %[1]q
  validations:
  - expression: >-
      (request.kind.kind == "Namespace" ? request.name : request.namespace).startsWith(%[2]q)
    message: Kild may only touch namespaces that start with %[3]s
  - expression: >-
      request.kind.kind != "Namespace" || (request.operation == "CREATE"
      ? (has(object.metadata.labels) && object.metadata.labels[?"%[4]s"].orValue("") == "kild")
      : (has(oldObject.metadata.labels) && oldObject.metadata.labels[?"%[4]s"].orValue("") == "kild"))
    message: Kild may only touch namespaces it made
  - expression: >-
      request.kind.kind != "Namespace" || request.operation == "DELETE"
      || (has(object.metadata.labels) && object.metadata.labels[?"%[7]s"].orValue("") in ["restricted", "baseline"])
      || (request.operation == "UPDATE" && has(object.metadata.labels) && has(oldObject.metadata.labels)
      && object.metadata.labels[?"%[7]s"] == oldObject.metadata.labels[?"%[7]s"])
    message: Kild may not take the pod security standard off a namespace
  - expression: >-
      request.kind.kind != "RoleBinding" || request.operation == "DELETE" || (object.roleRef.kind == "ClusterRole"
      && object.roleRef.name == %[5]q && has(namespaceObject.metadata.labels)
      && namespaceObject.metadata.labels[?"%[4]s"].orValue("") == "kild")
    message: Kild may only bind its own role in namespaces it made
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata:
  name: %[6]s
  labels: {%[4]s: kild}
spec:
  policyName: %[6]s
  validationActions: ["Deny"]
`, user, c.NamespacePrefix, c.NamespacePrefix, labelManaged, roleInside, bindingName(user), labelSecurity)
}

// missingRights are the rules Kild needs and does not have, in words.
func (k *cluster) missingRights(ctx context.Context) ([]string, error) {
	var out []string
	check := func(ns string, rules []rbacv1.PolicyRule) error {
		for _, r := range rules {
			for _, res := range r.Resources {
				var no []string
				for _, verb := range r.Verbs {
					name := ""
					if len(r.ResourceNames) > 0 {
						name = r.ResourceNames[0]
					}
					ok, err := k.may(ctx, ns, verb, r.APIGroups[0], res, name)
					if err != nil {
						return err
					}
					if !ok {
						no = append(no, verb)
					}
				}
				if len(no) > 0 {
					out = append(out, strings.Join(no, ", ")+" "+res)
				}
			}
		}
		return nil
	}
	if err := check("", clusterRules); err != nil {
		return nil, err
	}
	// What the second role gives cannot be asked before a namespace has it, so the role itself is read. An
	// admin has everything without it.
	if ok, err := k.may(ctx, k.cfg.NamespacePrefix+"check", "create", "batch", "jobs", ""); err != nil || ok {
		return out, err
	}
	role, err := k.cs.RbacV1().ClusterRoles().Get(ctx, roleInside, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		out = append(out, "the role "+roleInside+" (it does not exist)")
	case apierrors.IsForbidden(err): // said above: get clusterroles
	case err != nil:
		return nil, err
	default:
		for _, r := range insideRules {
			for _, res := range r.Resources {
				for _, verb := range r.Verbs {
					if !slices.ContainsFunc(role.Rules, func(h rbacv1.PolicyRule) bool {
						return has(h.APIGroups, r.APIGroups[0]) && has(h.Resources, res) && has(h.Verbs, verb) && len(h.ResourceNames) == 0
					}) {
						out = append(out, verb+" "+res+" in the role "+roleInside)
					}
				}
			}
		}
	}
	return out, nil
}

func has(l []string, s string) bool { return slices.Contains(l, s) || slices.Contains(l, "*") }
