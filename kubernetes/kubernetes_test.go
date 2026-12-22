package kubernetes_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	libk8s "github.com/ckotzbauer/libk8soci/pkg/kubernetes"
	"github.com/l3montree-dev/devguard-k8s-image-inventory/kubernetes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sclient "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// Kubernetes 1.36 + containerd >= 2.3 report only the config digest in
// status.containerStatuses[].image. The image name must come from the pod spec.
func TestExtractPodInfosDigestOnlyStatusImageUsesSpecImage(t *testing.T) {
	pod := corev1.Pod{
		ObjectMeta: meta.ObjectMeta{Name: "p", Namespace: "opendesk"},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{{Name: "init", Image: "docker.io/library/busybox@sha256:aaa"}},
			Containers:     []corev1.Container{{Name: "app", Image: "registry-1.docker.io/clamav/clamav@sha256:bbb"}},
		},
		Status: corev1.PodStatus{
			InitContainerStatuses: []corev1.ContainerStatus{{
				Name: "init", Image: "sha256:111", ImageID: "docker.io/library/busybox@sha256:aaa",
			}},
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: "app", Image: "sha256:247f41546a757f83fcee048f1eb6168a070ccd289ce02ce27924c7111fdb5095",
				ImageID: "registry-1.docker.io/clamav/clamav@sha256:85dbdcae",
			}},
		},
	}

	client := &kubernetes.KubeClient{Client: &libk8s.KubeClient{}}
	info := client.ExtractPodInfos(pod)

	images := map[string]string{}
	for _, c := range info.Containers {
		images[c.Name] = c.Image.Image
		assert.NotContains(t, c.Image.Image, "sha256:1", "image name must not be a bare config digest")
	}
	assert.Equal(t, "registry-1.docker.io/clamav/clamav@sha256:bbb", images["app"])
	assert.Equal(t, "docker.io/library/busybox@sha256:aaa", images["init"])
}

func TestExtractPodInfosKnowsDeploymentOfDeletedReplicaSet(t *testing.T) {
	controller := true
	replicaSetExists := true
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !replicaSetExists {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(appsv1.ReplicaSet{
			TypeMeta: meta.TypeMeta{Kind: "ReplicaSet", APIVersion: "apps/v1"},
			ObjectMeta: meta.ObjectMeta{Name: "web-1", Namespace: "ns", OwnerReferences: []meta.OwnerReference{
				{Kind: "Deployment", Name: "web", Controller: &controller},
			}},
		})
	}))
	defer api.Close()

	clientset, err := k8sclient.NewForConfig(&rest.Config{Host: api.URL})
	require.NoError(t, err)
	client := &kubernetes.KubeClient{Client: &libk8s.KubeClient{Client: clientset}}
	pod := corev1.Pod{ObjectMeta: meta.ObjectMeta{Name: "web-1-abc", Namespace: "ns", OwnerReferences: []meta.OwnerReference{
		{Kind: "ReplicaSet", Name: "web-1", UID: "rs-uid", Controller: &controller},
	}}}

	assert.Equal(t, "web", client.ExtractPodInfos(pod).OwnerReferences.Name)

	replicaSetExists = false
	owner := client.ExtractPodInfos(pod).OwnerReferences
	assert.Equal(t, "Deployment", owner.Kind)
	assert.Equal(t, "web", owner.Name)
}
