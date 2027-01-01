package environments

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"regexp"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	sigsyaml "sigs.k8s.io/yaml"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/fnsecrets"
	"github.com/ns-consult/flyerbase/internal/functions"
	"github.com/ns-consult/flyerbase/internal/subject"
)

const (
	// AppFunctionsLabel is on the pod that runs the functions of spec.app, and its
	// network policy goes by it. It isn't functions.FunctionLabel, whose policies
	// allow more, and policies only ever add up.
	AppFunctionsLabel  = "flyerbase.dev/app-functions"
	appFunctionsPolicy = "flyerbase-app-functions"
	// appFunctions names their Deployment, Service and ConfigMap. The front knows it.
	appFunctions = "flyerbase-app-functions"
	// functionsContainer is the one that runs them.
	functionsContainer = "functions"
	// functionsEgress is how fast an app's functions send, in bits a second.
	functionsEgress = "10M"
	filesKey        = "files.json.gz"
)

var digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// functionsImage is the image that images.digests.flyerbase-app-functions of the
// operator's values names, in the repository of the services' images.
func (a *Apps) functionsImage() (string, error) {
	type images struct {
		Images struct {
			Repository string            `json:"repository"`
			Digests    map[string]string `json:"digests"`
		} `json:"images"`
	}
	var v images
	if err := sigsyaml.Unmarshal([]byte(strings.NewReplacer("{project}", "example", "{env}", "prod", "{label}", "example").Replace(a.Values)), &v); err != nil {
		return "", err
	}
	digest := v.Images.Digests[appFunctions]
	if digest == "" {
		return "", nil
	}
	if !digestPattern.MatchString(digest) {
		return "", fmt.Errorf("images.digests.%s: %q is no digest", appFunctions, digest)
	}
	repository := v.Images.Repository
	if repository == "" {
		chart, _ := a.chart.Values["images"].(map[string]any)
		repository, _ = chart["repository"].(string)
	}
	return repository + "/" + appFunctions + "@" + digest, nil
}

// checkFunctions refuses functions that can't run here, or not as walled in as
// they have to be.
func (a *Apps) checkFunctions(ctx context.Context, env *v1alpha1.Environment) error {
	f := env.Spec.App.Functions
	if f == nil {
		return nil
	}
	if a.FunctionsImage == "" {
		return notReady{"NoFunctions", "this cluster runs no functions of apps (-app-functions-image, or images.digests.flyerbase-app-functions in -app-values)"}
	}
	if err := checkFiles(f.Files); err != nil {
		return notReady{"InvalidFunctions", "spec.app.functions: " + err.Error()}
	}
	// The other controller makes it. Without it the code could connect anywhere.
	var policy networkingv1.NetworkPolicy
	if err := a.Get(ctx, client.ObjectKey{Namespace: env.Status.Namespace, Name: appFunctionsPolicy}, &policy); err != nil {
		return fmt.Errorf("the functions' network policy: %w", err)
	}
	return nil
}

// functions are the objects that run an app's functions: one pod for all, which
// sleeps and wakes with the app's services.
func (a *Apps) functions(env *v1alpha1.Environment, auth map[string]any) ([]*unstructured.Unstructured, error) {
	f := env.Spec.App.Functions
	project, name := env.Spec.Project, env.Spec.Environment
	issuer, _ := auth["issuer"].(string)
	audience, _ := auth["audience"].(string)

	var list []corev1.EnvVar
	for _, v := range [][2]string{
		{"PORT", "8080"},
		{"FLYERBASE_PROJECT", project},
		{"FLYERBASE_ENV", name},
		{"FLYERBASE_ISSUER", issuer},
		{"FLYERBASE_AUDIENCE", cmp.Or(audience, subject.Account(project, name))},
		{"FLYERBASE_JWKS_URL", "http://flyerbase-auth:8080/.well-known/jwks.json"},
		{"FLYERBASE_DATA_URL", "http://flyerbase-data:8080"},
	} {
		list = append(list, corev1.EnvVar{Name: v[0], Value: v[1]})
	}

	labels := map[string]string{"app.kubernetes.io/name": appFunctions, AppFunctionsLabel: "true"}
	sum := sha256.Sum256(f.Files)
	pod := corev1.PodSpec{
		AutomountServiceAccountToken: ptr.To(false),
		EnableServiceLinks:           ptr.To(false),
		// A little more than a function may take.
		TerminationGracePeriodSeconds: ptr.To(int64(65)),
		SecurityContext: &corev1.PodSecurityContext{
			RunAsNonRoot: ptr.To(true), RunAsUser: ptr.To(int64(65532)), RunAsGroup: ptr.To(int64(65532)),
			SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
		Containers: []corev1.Container{{
			Name: functionsContainer, Image: a.FunctionsImage,
			Args:  []string{"dist/src/run-app-main.js", "/functions/" + filesKey},
			Ports: []corev1.ContainerPort{{Name: "http", ContainerPort: 8080, Protocol: corev1.ProtocolTCP}},
			Env:   list,
			EnvFrom: []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: fnsecrets.SecretOf(AppCodebase)}, Optional: ptr.To(true),
			}}},
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m"), corev1.ResourceMemory: resource.MustParse("128Mi"), corev1.ResourceEphemeralStorage: resource.MustParse("64Mi")},
				Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("256Mi"), corev1.ResourceEphemeralStorage: resource.MustParse("128Mi")},
			},
			SecurityContext: &corev1.SecurityContext{
				AllowPrivilegeEscalation: ptr.To(false), ReadOnlyRootFilesystem: ptr.To(true),
				Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			},
			ReadinessProbe: probe(1, 3),
			// Code that never gives the processor back answers nobody.
			LivenessProbe: probe(20, 3),
			VolumeMounts:  []corev1.VolumeMount{{Name: "files", MountPath: "/functions", ReadOnly: true}, {Name: "tmp", MountPath: "/tmp"}},
		}},
		Volumes: []corev1.Volume{
			{Name: "files", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: appFunctions}}}},
			// In memory, which counts as the pod's. On the node's disk the limit is looked at
			// once in a while, and until then the code could fill it.
			{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory, SizeLimit: ptr.To(resource.MustParse("64Mi"))}}},
		},
	}
	if a.FunctionRuntime != "" {
		pod.RuntimeClassName = ptr.To(a.FunctionRuntime)
	}
	deployment := &appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: metav1.ObjectMeta{Name: appFunctions},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": appFunctions}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels, Annotations: map[string]string{
					"flyerbase.dev/files": hex.EncodeToString(sum[:8]),
					// Only where the cluster's network knows it. Traffic to the internet costs money.
					"kubernetes.io/egress-bandwidth": functionsEgress,
				}},
				Spec: pod,
			},
		},
	}
	service := &corev1.Service{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
		ObjectMeta: metav1.ObjectMeta{Name: appFunctions},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app.kubernetes.io/name": appFunctions},
			Ports:    []corev1.ServicePort{{Name: "http", Port: 8080, TargetPort: intstr.FromInt32(8080), Protocol: corev1.ProtocolTCP}},
		},
	}
	out := []*unstructured.Unstructured{{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": appFunctions}, "binaryData": map[string]any{filesKey: base64.StdEncoding.EncodeToString(f.Files)}}}}
	for _, o := range []any{service, deployment} {
		m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(o)
		if err != nil {
			return nil, err
		}
		delete(m, "status")
		out = append(out, &unstructured.Unstructured{Object: m})
	}
	return out, nil
}

// maxFiles is what the files of an app's functions may have when they are unpacked.
const maxFiles = 8 << 20

func checkFiles(packed []byte) error {
	r, err := gzip.NewReader(bytes.NewReader(packed))
	if err != nil {
		return fmt.Errorf("files: %w", err)
	}
	raw, err := io.ReadAll(io.LimitReader(r, maxFiles+1))
	if err != nil {
		return fmt.Errorf("files: %w", err)
	}
	if len(raw) > maxFiles {
		return fmt.Errorf("the files have more than %d MiB", maxFiles>>20)
	}
	var files map[string]string
	if err := json.Unmarshal(raw, &files); err != nil {
		return errors.New("files: want a JSON object of texts")
	}
	for name := range files {
		if name == "." || !fs.ValidPath(name) || strings.ContainsAny(name, "\\\x00") || slices.Contains(strings.Split(name, "/"), "node_modules") {
			return fmt.Errorf("%q can't be the name of a file there", name)
		}
	}
	return nil
}

func probe(period, failures int32) *corev1.Probe {
	return &corev1.Probe{PeriodSeconds: period, FailureThreshold: failures, TimeoutSeconds: 5,
		ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/.healthz", Port: intstr.FromInt32(8080)}}}
}

// restartFunctions starts an app's functions again, which read their secrets when
// they start.
func restartFunctions(ctx context.Context, c client.Client, ns string) error {
	patch, err := json.Marshal(map[string]any{"spec": map[string]any{"template": map[string]any{"metadata": map[string]any{
		"annotations": map[string]string{functions.SecretsAnnotation: time.Now().UTC().Format(time.RFC3339Nano)}}}}})
	if err != nil {
		return err
	}
	d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: appFunctions}}
	err = c.Patch(ctx, d, client.RawPatch(types.MergePatchType, patch))
	if apierrors.IsNotFound(err) {
		return nil // it has none
	}
	return err
}
