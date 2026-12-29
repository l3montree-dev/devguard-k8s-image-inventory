package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	libk8s "github.com/ckotzbauer/libk8soci/pkg/kubernetes"
	"github.com/ckotzbauer/libk8soci/pkg/oci"
	"github.com/l3montree-dev/devguard-k8s-image-inventory/kubernetes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sclient "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
)

type fakeScanner struct {
	err   error
	calls int
}

func (f *fakeScanner) ExecuteTrivy(img *oci.RegistryImage) (string, error) {
	f.calls++
	return "sbom", f.err
}

type fakeTarget struct {
	err     error
	calls   int
	removed []kubernetes.ImageInNamespace
}

func (f *fakeTarget) ProcessSbom(ctx *TargetContext) error { f.calls++; return f.err }
func (f *fakeTarget) LoadImages() ([]kubernetes.ImageInNamespace, error) {
	return nil, nil
}
func (f *fakeTarget) Remove(images []kubernetes.ImageInNamespace) error {
	f.removed = append(f.removed, images...)
	return nil
}

func podWithImage(image string) kubernetes.PodInfo {
	return kubernetes.PodInfo{PodInfo: libk8s.PodInfo{
		PodName:      "p",
		PodNamespace: "opendesk",
		Containers: []*libk8s.ContainerInfo{
			{Name: "app", Image: &oci.RegistryImage{Image: image, ImageID: image}},
		},
	}}
}

func newTestProcessor(s *fakeScanner, t *fakeTarget) *Processor {
	return &Processor{
		K8s:      &kubernetes.KubeClient{Client: &libk8s.KubeClient{}},
		trivy:    s,
		Targets:  []Target{t},
		imageMap: make(map[string]string),
	}
}

func TestScanPodFailedScanIsRetried(t *testing.T) {
	scanner := &fakeScanner{err: errors.New("401 unauthorized")}
	target := &fakeTarget{}
	p := newTestProcessor(scanner, target)
	pod := podWithImage("registry-1.docker.io/clamav/clamav@sha256:aaa")

	p.scanPod(pod)
	p.scanPod(pod)

	assert.Equal(t, 2, scanner.calls, "a failed scan must not mark the image as scanned")
	assert.Empty(t, p.imageMap)
	assert.Equal(t, 0, target.calls)
}

func TestScanPodFailedTargetIsRetried(t *testing.T) {
	scanner := &fakeScanner{}
	target := &fakeTarget{err: errors.New("devguard down")}
	p := newTestProcessor(scanner, target)
	pod := podWithImage("quay.io/foo/bar:v1")

	p.scanPod(pod)
	p.scanPod(pod)

	assert.Equal(t, 2, scanner.calls, "an image whose sbom could not be delivered must not be marked as scanned")
	assert.Empty(t, p.imageMap)
}

func clusterPod(namespace, name, ownerKind, ownerName, image string) *corev1.Pod {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "build", Image: image}}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
			{Name: "build", Image: image, ImageID: "docker.io/library/golang@sha256:aaa"},
		}},
	}
	if ownerKind != "" {
		controller := true
		pod.OwnerReferences = []metav1.OwnerReference{{Kind: ownerKind, Name: ownerName, Controller: &controller}}
	}
	return pod
}

func TestCleanupImages(t *testing.T) {
	const image = "golang:1.25"

	tests := map[string]struct {
		deleted            *corev1.Pod
		running            []any
		expectRemoved      bool
		expectedSubProject string
	}{
		"ownerless pod is deleted below the namespace": {
			deleted:       clusterPod("ci", "runner-1", "", "", image),
			expectRemoved: true,
		},
		"job pod is deleted below the namespace": {
			deleted:       clusterPod("ci", "job-1-abc", "Job", "job-1", image),
			expectRemoved: true,
		},
		"workload pod is deleted below its controller": {
			deleted:            clusterPod("ci", "db-0", "StatefulSet", "db", image),
			expectRemoved:      true,
			expectedSubProject: "ci/db",
		},
		"other ownerless pod still uses the image": {
			deleted: clusterPod("ci", "runner-1", "", "", image),
			running: []any{clusterPod("ci", "runner-2", "", "", image)},
		},
		"replica of the same workload still uses the image": {
			deleted: clusterPod("ci", "db-0", "StatefulSet", "db", image),
			running: []any{clusterPod("ci", "db-1", "StatefulSet", "db", image)},
		},
		"usage in another namespace does not count": {
			deleted:       clusterPod("ci", "runner-1", "", "", image),
			running:       []any{clusterPod("other", "runner-2", "", "", image)},
			expectRemoved: true,
		},
		"usage by a workload does not keep the namespace artifact": {
			deleted:       clusterPod("ci", "runner-1", "", "", image),
			running:       []any{clusterPod("ci", "db-0", "StatefulSet", "db", image)},
			expectRemoved: true,
		},
		"other tag with the same digest does not count": {
			deleted:       clusterPod("ci", "runner-1", "", "", image),
			running:       []any{clusterPod("ci", "runner-2", "", "", "golang:1.25.0")},
			expectRemoved: true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			target := &fakeTarget{}
			p := newTestProcessor(&fakeScanner{}, target)
			info := p.K8s.ExtractPodInfos(*tc.deleted)

			p.cleanupImagesIfNeeded(info, info.Containers, tc.running)

			if !tc.expectRemoved {
				assert.Empty(t, target.removed)
				return
			}
			if assert.Len(t, target.removed, 1) {
				payload := buildDeletePayload(target.removed[0])
				assert.Equal(t, "ci", payload.ProjectExternalEntityID)
				assert.Equal(t, tc.expectedSubProject, payload.SubProjectExternalEntityID)
				assert.Equal(t, "pkg:oci/golang@1.25?repository_url=docker.io/library/golang", payload.Artifact)
			}
		})
	}
}

func TestScanPodSkipsOnlyIdenticalImages(t *testing.T) {
	api := httptest.NewServer(http.NotFoundHandler())
	defer api.Close()
	client, err := k8sclient.NewForConfig(&rest.Config{Host: api.URL})
	require.NoError(t, err)

	pod := func(owner, container, image, imageID string) kubernetes.PodInfo {
		return kubernetes.PodInfo{
			PodInfo: libk8s.PodInfo{PodName: "p", PodNamespace: "ns", Containers: []*libk8s.ContainerInfo{
				{Name: container, Image: &oci.RegistryImage{Image: image, ImageID: imageID}},
			}},
			OwnerReferences: metav1.OwnerReference{Kind: "Deployment", Name: owner},
		}
	}

	tests := map[string]struct {
		second        kubernetes.PodInfo
		expectedScans int
	}{
		"same image":         {second: pod("web", "app", "quay.io/foo/app:v1", "a"), expectedScans: 1},
		"new tag":            {second: pod("web", "app", "quay.io/foo/app:v2", "b"), expectedScans: 2},
		"same tag, new hash": {second: pod("web", "app", "quay.io/foo/app:v1", "b"), expectedScans: 2},
		"other container":    {second: pod("web", "sidecar", "quay.io/foo/app:v1", "a"), expectedScans: 2},
		"other workload":     {second: pod("worker", "app", "quay.io/foo/app:v1", "a"), expectedScans: 2},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			scanner, target := &fakeScanner{}, &fakeTarget{}
			p := newTestProcessor(scanner, target)
			p.K8s.Client.Client = client

			p.scanPod(pod("web", "app", "quay.io/foo/app:v1", "a"))
			p.scanPod(tc.second)

			assert.Equal(t, tc.expectedScans, scanner.calls)
			assert.Equal(t, tc.expectedScans, target.calls)
		})
	}
}

func TestDeletedPod(t *testing.T) {
	pod := clusterPod("ci", "runner-1", "", "", "golang:1.25")

	got, ok := deletedPod(pod)
	assert.True(t, ok)
	assert.Same(t, pod, got)

	got, ok = deletedPod(cache.DeletedFinalStateUnknown{Key: "ci/runner-1", Obj: pod})
	assert.True(t, ok)
	assert.Same(t, pod, got)

	_, ok = deletedPod(cache.DeletedFinalStateUnknown{Key: "ci/runner-1"})
	assert.False(t, ok)
}

func TestPodsMissingInTargetReportsAllContainersAsUsed(t *testing.T) {
	pod := podWithImage("quay.io/foo/app:v1")
	pod.Containers = append(pod.Containers, &libk8s.ContainerInfo{Name: "sidecar", Image: &oci.RegistryImage{Image: "quay.io/foo/sidecar:v1"}})

	missing, used := podsMissingInTarget([]kubernetes.PodInfo{pod}, nil)
	assert.Len(t, missing, 1)
	assert.Len(t, used, 2)

	missing, used = podsMissingInTarget([]kubernetes.PodInfo{pod}, used)
	assert.Empty(t, missing)
	assert.Len(t, used, 2)
}

func TestScannedImagesConcurrentAccess(t *testing.T) {
	p := newTestProcessor(&fakeScanner{}, &fakeTarget{})
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			p.markScanned("key", "id")
			p.alreadyScanned("key", "id")
			p.forgetScan("key")
		})
	}
	wg.Wait()
	assert.Empty(t, p.imageMap)
}
