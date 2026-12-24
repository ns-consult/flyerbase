package functions

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
)

// Builder turns Function source into an image with the Cloud Native
// Buildpacks lifecycle, run as a Kubernetes Job in the Function's namespace
// (ADR-0008). One build per distinct source spec; its image is pinned by
// digest and becomes a new Knative revision.
type Builder struct {
	// Registry is where images go, such as kind-registry:5000/functions or
	// us-east1-docker.pkg.dev/p/functions. Empty disables source builds.
	Registry string
	// Insecure is true for a plain-HTTP registry (the local kind one).
	Insecure bool
	// BuilderImage is a CNB builder with the lifecycle at /cnb/lifecycle.
	BuilderImage string
	// FetchImage has git, wget and tar, to fetch the source.
	FetchImage string
	// PushSecret names a kubernetes.io/dockerconfigjson Secret, in each
	// function namespace, that may push to Registry. Empty means none.
	PushSecret string
	// Digest reads the built digest from a finished Job. Nil reads the
	// termination message of the Job's pod.
	Digest func(ctx context.Context, c client.Client, job *batchv1.Job) (string, error)
}

// Defaults for the builder images.
const (
	DefaultBuilderImage = "paketobuildpacks/builder-jammy-base:latest"
	DefaultFetchImage   = "alpine/git:latest"
	// PlatformAPI is the Buildpacks platform API version for the lifecycle.
	PlatformAPI = "0.13"
	// BuildLabel marks build Jobs with their Function.
	BuildLabel = "flyerbase.dev/build-of"
)

// SourceKey identifies a source spec: a build is reused while it is equal.
func SourceKey(s *v1alpha1.FunctionSource) string {
	raw, _ := json.Marshal(s)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])[:12]
}

// buildState is where a Function's source build stands.
type buildState int

const (
	buildDone buildState = iota
	buildRunning
	buildFailed
)

// ensureBuild returns the image for fn's source, starting a build Job if
// none exists for this source yet. st.Build tracks it.
func (r *Reconciler) ensureBuild(ctx context.Context, fn *v1alpha1.Function, st *v1alpha1.FunctionStatus, runtimeClass string) (string, buildState, string, error) {
	b := r.Builder
	if b == nil || b.Registry == "" {
		return "", buildFailed, "this controller has no registry for builds (-registry); set spec.image", nil
	}
	key := SourceKey(fn.Spec.Source)
	if st.Build != nil && st.Build.Source == key && st.Build.Image != "" {
		return st.Build.Image, buildDone, "", nil
	}
	name := jobName(fn.Name, key)
	st.Build = &v1alpha1.BuildStatus{Job: name, Source: key}

	var job batchv1.Job
	err := r.Get(ctx, client.ObjectKey{Namespace: fn.Namespace, Name: name}, &job)
	if apierrors.IsNotFound(err) {
		job := b.job(fn, name, key)
		if runtimeClass != "" {
			// Builds run the source's install scripts.
			job.Spec.Template.Spec.RuntimeClassName = &runtimeClass
		}
		if err := controllerutil.SetControllerReference(fn, job, r.Scheme()); err != nil {
			return "", buildFailed, "", err
		}
		if err := r.Create(ctx, job); err != nil && !apierrors.IsAlreadyExists(err) {
			return "", buildFailed, "", err
		}
		return "", buildRunning, "started build " + name, nil
	}
	if err != nil {
		return "", buildFailed, "", err
	}
	for _, c := range job.Status.Conditions {
		if c.Status != corev1.ConditionTrue {
			continue
		}
		switch c.Type {
		case batchv1.JobFailed:
			return "", buildFailed, fmt.Sprintf("build %s failed: %s; see kubectl logs job/%s --all-containers", name, c.Message, name), nil
		case batchv1.JobComplete:
			digest := b.Digest
			if digest == nil {
				digest = podDigest
			}
			d, err := digest(ctx, r.Client, &job)
			if err != nil {
				return "", buildFailed, "", err
			}
			if !strings.HasPrefix(d, "sha256:") {
				return "", buildFailed, fmt.Sprintf("build %s reported no digest", name), nil
			}
			st.Build.Image = b.repo(fn) + "@" + d
			return st.Build.Image, buildDone, "", nil
		}
	}
	return "", buildRunning, "building " + name, nil
}

// jobName is {function}-build-{key}, within the 63 characters a Job's pods
// can label.
func jobName(fn, key string) string {
	const suffix = 7 + 12 // "-build-" + key
	if len(fn) > 63-suffix {
		fn = strings.TrimRight(fn[:63-suffix], "-")
	}
	return fn + "-build-" + key
}

// repo is the image repository for a function: {registry}/{namespace}-{name}.
func (b *Builder) repo(fn *v1alpha1.Function) string {
	return strings.TrimSuffix(b.Registry, "/") + "/" + fn.Namespace + "-" + fn.Name
}

// job is the build: an init container fetches the source and writes the
// buildpack settings, then the lifecycle's creator detects, builds and
// exports the image, and writes its digest as the termination message.
func (b *Builder) job(fn *v1alpha1.Function, name, key string) *batchv1.Job {
	src := fn.Spec.Source
	image := b.repo(fn) + ":" + key
	sub := path.Clean("/" + src.Path)

	var fetch strings.Builder
	fetch.WriteString("set -eu\nmkdir -p /tmp/src /platform/env\n")
	if src.Git != "" {
		fetch.WriteString(`if [ -n "${GIT_USERNAME:-}" ]; then git config --global credential.helper '!f() { echo "username=$GIT_USERNAME"; echo "password=$GIT_PASSWORD"; }; f'; fi` + "\n")
		fetch.WriteString(`git clone --quiet "$SOURCE_GIT" /tmp/src` + "\n")
		fetch.WriteString(`if [ -n "$SOURCE_REVISION" ]; then git -C /tmp/src checkout --quiet "$SOURCE_REVISION"; fi` + "\n")
		fetch.WriteString(`echo "source $(git -C /tmp/src rev-parse HEAD)"` + "\n")
	} else {
		fetch.WriteString(`wget -qO- "$SOURCE_ARCHIVE" | tar -xz -C /tmp/src` + "\n")
	}
	fetch.WriteString(`cp -a "/tmp/src$SOURCE_PATH/." /workspace/` + "\n")
	env := []corev1.EnvVar{
		{Name: "SOURCE_GIT", Value: src.Git},
		{Name: "SOURCE_REVISION", Value: src.Revision},
		{Name: "SOURCE_ARCHIVE", Value: src.Archive},
		{Name: "SOURCE_PATH", Value: strings.TrimSuffix(sub, "/")},
	}
	for i, e := range src.Env {
		// Buildpacks read settings from /platform/env/{NAME}.
		v := fmt.Sprintf("BUILD_ENV_%d", i)
		env = append(env, corev1.EnvVar{Name: v, Value: e.Value})
		fmt.Fprintf(&fetch, "printf %%s \"$%s\" > /platform/env/%s\n", v, e.Name)
	}
	// The lifecycle builds as the builder's unprivileged CNB user, which
	// may write to the app directory (node_modules, for one).
	fetch.WriteString("chmod -R a+rwX /workspace /platform\n")
	if src.GitSecretName != "" {
		for _, k := range []string{"username", "password"} {
			env = append(env, corev1.EnvVar{Name: "GIT_" + strings.ToUpper(k), ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: src.GitSecretName}, Key: k},
			}})
		}
	}

	creator := []string{"/cnb/lifecycle/creator", "-app=/workspace", "-layers=/layers", "-cache-dir=/cache",
		"-platform=/platform", "-report=/layers/report.toml", "-log-level=info"}
	creator = append(creator, image)
	script := strings.Join(creator, " ") +
		` && sed -n 's/^ *digest = "\(sha256:[0-9a-f]*\)".*/\1/p' /layers/report.toml > /dev/termination-log`

	mounts := []corev1.VolumeMount{
		{Name: "workspace", MountPath: "/workspace"}, {Name: "platform", MountPath: "/platform"},
		{Name: "layers", MountPath: "/layers"}, {Name: "cache", MountPath: "/cache"},
	}
	volumes := []corev1.Volume{}
	for _, m := range mounts {
		volumes = append(volumes, corev1.Volume{Name: m.Name, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
	}
	creatorMounts := mounts
	// The platform API this controller speaks to the lifecycle (pack sets
	// it the same way); lifecycles from 0.17 on support it.
	creatorEnv := []corev1.EnvVar{{Name: "CNB_PLATFORM_API", Value: PlatformAPI}}
	if b.Insecure {
		// Plain HTTP to this registry (lifecycle 0.18 and later).
		creatorEnv = append(creatorEnv, corev1.EnvVar{Name: "CNB_INSECURE_REGISTRIES", Value: strings.SplitN(b.Registry, "/", 2)[0]})
	}
	if b.PushSecret != "" {
		volumes = append(volumes, corev1.Volume{Name: "push", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName: b.PushSecret, Items: []corev1.KeyToPath{{Key: corev1.DockerConfigJsonKey, Path: "config.json"}},
		}}})
		creatorMounts = append(creatorMounts, corev1.VolumeMount{Name: "push", MountPath: "/docker", ReadOnly: true})
		creatorEnv = append(creatorEnv, corev1.EnvVar{Name: "DOCKER_CONFIG", Value: "/docker"})
	}

	labels := map[string]string{BuildLabel: fn.Name}
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: fn.Namespace, Labels: labels},
		Spec: batchv1.JobSpec{
			BackoffLimit:            ptr.To[int32](1),
			ActiveDeadlineSeconds:   ptr.To[int64](1800),
			TTLSecondsAfterFinished: ptr.To[int32](24 * 3600),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					InitContainers: []corev1.Container{{
						Name: "fetch", Image: b.FetchImage, Command: []string{"/bin/sh", "-c", fetch.String()},
						Env: env, VolumeMounts: mounts,
					}},
					Containers: []corev1.Container{{
						Name: "build", Image: b.BuilderImage, Command: []string{"/bin/bash", "-c", script},
						Env: creatorEnv, VolumeMounts: creatorMounts,
						// Started as root, the lifecycle takes ownership of
						// the layers and cache, then drops to the CNB user.
						SecurityContext: &corev1.SecurityContext{RunAsUser: ptr.To[int64](0)},
					}},
					Volumes: volumes,
				},
			},
		},
	}
}

// podDigest reads the digest the build container wrote as its termination
// message.
func podDigest(ctx context.Context, c client.Client, job *batchv1.Job) (string, error) {
	var pods corev1.PodList
	if err := c.List(ctx, &pods, client.InNamespace(job.Namespace), client.MatchingLabels{"batch.kubernetes.io/job-name": job.Name}); err != nil {
		return "", err
	}
	for _, p := range pods.Items {
		for _, s := range p.Status.ContainerStatuses {
			if s.Name == "build" && s.State.Terminated != nil && s.State.Terminated.ExitCode == 0 {
				return strings.TrimSpace(s.State.Terminated.Message), nil
			}
		}
	}
	return "", fmt.Errorf("no finished build pod for job %s", job.Name)
}
