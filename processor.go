package main

import (
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"sync"
	"syscall"

	libk8s "github.com/ckotzbauer/libk8soci/pkg/kubernetes"
	"github.com/ckotzbauer/libk8soci/pkg/oci"
	"github.com/l3montree-dev/devguard-k8s-image-inventory/kubernetes"
	parser "github.com/novln/docker-parser"

	"k8s.io/client-go/tools/cache"

	corev1 "k8s.io/api/core/v1"
)

type sbomScanner interface {
	ExecuteTrivy(img *oci.RegistryImage) (string, error)
}

type Processor struct {
	K8s     *kubernetes.KubeClient
	trivy   sbomScanner
	Targets []Target
	// maps an image to the image ID it was last scanned with
	imageMap map[string]string
	// the initial scan runs concurrently to the pod event handlers
	imageMapMu sync.Mutex
}

func NewProcessor(k8s *kubernetes.KubeClient, triv *Trivy) *Processor {
	targets := initTargets()

	return &Processor{K8s: k8s, trivy: triv, Targets: targets, imageMap: make(map[string]string)}
}

func (p *Processor) ListenForPods() {
	namespaces, err := p.K8s.NewNamespaceFilter(ProvidedConfig.NamespaceLabelSelector, ProvidedConfig.IgnoreNamespaces)
	if err != nil {
		slog.Error("Invalid namespace label selector.", "err", err)
		return
	}

	var informer cache.SharedIndexInformer
	informer, err = p.K8s.StartPodInformer(ProvidedConfig.PodLabelSelector, namespaces, cache.ResourceEventHandlerFuncs{
		UpdateFunc: func(old, new any) {
			oldPod := old.(*corev1.Pod)
			newPod := new.(*corev1.Pod)
			oldInfo := p.K8s.ExtractPodInfos(*oldPod)
			newInfo := p.K8s.ExtractPodInfos(*newPod)

			var removedContainers []*libk8s.ContainerInfo
			newInfo.Containers, removedContainers = getChangedContainers(oldInfo.PodInfo, newInfo.PodInfo)
			p.scanPod(newInfo)

			p.cleanupImagesIfNeeded(newInfo, removedContainers, informer.GetStore().List())
		},
		DeleteFunc: func(obj any) {
			pod, ok := deletedPod(obj)
			if !ok {
				slog.Warn("Unexpected object in delete event", "type", fmt.Sprintf("%T", obj))
				return
			}
			info := p.K8s.ExtractPodInfos(*pod)

			p.cleanupImagesIfNeeded(info, info.Containers, informer.GetStore().List())
		},
	})

	if err != nil {
		slog.Error("Can't listen for pod-changes.", "err", err)
		return
	}

	p.runInformerAsync(informer, namespaces)
}

func (p *Processor) ProcessAllPods(pods []kubernetes.PodInfo, allImages []kubernetes.ImageInNamespace) {
	p.executeScans(pods, allImages)
}

func (p *Processor) alreadyScanned(key, imageID string) bool {
	p.imageMapMu.Lock()
	defer p.imageMapMu.Unlock()
	scannedID, ok := p.imageMap[key]
	return ok && scannedID == imageID
}

func (p *Processor) markScanned(key, imageID string) {
	p.imageMapMu.Lock()
	defer p.imageMapMu.Unlock()
	p.imageMap[key] = imageID
}

func (p *Processor) forgetScan(key string) {
	p.imageMapMu.Lock()
	defer p.imageMapMu.Unlock()
	delete(p.imageMap, key)
}

// The informer delivers a tombstone instead of the pod if it missed the delete event,
// e.g. while the watch connection was interrupted.
func deletedPod(obj any) (*corev1.Pod, bool) {
	if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = tombstone.Obj
	}
	pod, ok := obj.(*corev1.Pod)
	return pod, ok
}

func podsMissingInTarget(pods []kubernetes.PodInfo, targetImages []kubernetes.ImageInNamespace) (missing []kubernetes.PodInfo, usedImages []kubernetes.ImageInNamespace) {
	for _, pod := range pods {
		isMissing := false
		for _, c := range pod.Containers {
			image := pod.ImageOf(c)
			usedImages = append(usedImages, image)
			isMissing = isMissing || !containsImage(targetImages, image)
		}
		if isMissing {
			slog.Debug("Pod needs to be analyzed", "pod", pod.PodName, "namespace", pod.PodNamespace)
			missing = append(missing, pod)
		}
	}
	return missing, usedImages
}

func (p *Processor) scanPod(pod kubernetes.PodInfo) {
	errOccurred := false
	p.K8s.InjectPullSecrets(pod.PodInfo)

	for _, container := range pod.Containers {
		key := pod.ImageOf(container).String()
		if /*p.K8s.HasAnnotation(pod.Annotations, container) ||*/ p.alreadyScanned(key, container.Image.ImageID) {
			slog.Debug("Image already scanned", "image", container.Image.Image)
			continue
		}

		sbom, err := p.trivy.ExecuteTrivy(container.Image)
		if err != nil {
			slog.Error("scan failed", "err", err, "image", container.Image.Image)
			errOccurred = true
			continue
		}

		delivered := true
		for _, t := range p.Targets {
			err = t.ProcessSbom(NewContext(sbom, container.Image, container, &pod))
			delivered = delivered && err == nil
		}

		if !delivered {
			errOccurred = true
			continue
		}

		// only skip the image next time if the scan and the delivery succeeded
		p.markScanned(key, container.Image.ImageID)
	}

	if !errOccurred && len(pod.Containers) > 0 {
		p.K8s.UpdatePodAnnotation(pod.PodInfo)
	}
}

func initTargets() []Target {
	targets := make([]Target, 0)

	if ProvidedConfig.DevGuardToken == "" || ProvidedConfig.DevGuardProjectURL == "" {
		panic("DevGuard token and project URL must be provided in the configuration.")
	}

	t := NewDevGuardTarget(ProvidedConfig.DevGuardToken, ProvidedConfig.DevGuardProjectURL, nil)
	targets = append(targets, t)

	return targets
}

func (p *Processor) executeScans(pods []kubernetes.PodInfo, allImages []kubernetes.ImageInNamespace) {
	for _, pod := range pods {
		p.scanPod(pod)
	}

	for _, t := range p.Targets {
		targetImages, err := t.LoadImages()

		if err != nil {
			slog.Error("Failed to load images from target", "err", err)
			continue
		}

		removableImages := make([]kubernetes.ImageInNamespace, 0)
		for _, t := range targetImages {
			//	slog.Debug("Checking image for removal", "image", t.String())
			if !containsImage(allImages, t) {
				removableImages = append(removableImages, t)
				p.forgetScan(t.String())

				slog.Debug("Image marked for removal", "image", t.String())
			}
		}

		if len(removableImages) > 0 {
			t.Remove(removableImages)
		}
	}
}

func getChangedContainers(oldPod, newPod libk8s.PodInfo) ([]*libk8s.ContainerInfo, []*libk8s.ContainerInfo) {
	addedContainers := make([]*libk8s.ContainerInfo, 0)
	removedContainers := make([]*libk8s.ContainerInfo, 0)
	for _, c := range newPod.Containers {
		if !containsContainerImage(oldPod.Containers, c.Image.ImageID) {
			addedContainers = append(addedContainers, c)
		}
	}

	for _, c := range oldPod.Containers {
		if !containsContainerImage(newPod.Containers, c.Image.ImageID) {
			removedContainers = append(removedContainers, c)
		}
	}

	return addedContainers, removedContainers
}

func containsImage(images []kubernetes.ImageInNamespace, target kubernetes.ImageInNamespace) bool {
	targetParsed, err := parser.Parse(target.Image.Image)
	if err != nil {
		return false
	}

	for _, candidate := range images {
		if candidate.Namespace != target.Namespace || candidate.ContainerName != target.ContainerName || !sameController(candidate.ControllerName, target.ControllerName) {
			continue
		}
		candidateParsed, err := parser.Parse(candidate.Image.Image)
		if err != nil {
			continue
		}
		if candidateParsed.Remote() == targetParsed.Remote() {
			return true
		}
	}

	return false
}

func sameController(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func containsContainerImage(containers []*libk8s.ContainerInfo, image string) bool {
	for _, c := range containers {
		if c.Image.ImageID == image {
			return true
		}
	}

	return false
}

func (p *Processor) cleanupImagesIfNeeded(info kubernetes.PodInfo, removedContainers []*libk8s.ContainerInfo, allPods []any) {
	if len(removedContainers) == 0 {
		return
	}

	usedImages := make([]kubernetes.ImageInNamespace, 0)
	for _, po := range allPods {
		pod := po.(*corev1.Pod)
		if pod.Namespace != info.PodNamespace {
			continue
		}

		podInfo := p.K8s.ExtractPodInfos(*pod)
		for _, c := range podInfo.Containers {
			usedImages = append(usedImages, podInfo.ImageOf(c))
		}
	}

	images := make([]kubernetes.ImageInNamespace, 0)
	for _, c := range removedContainers {
		imageWithNamespace := info.ImageOf(c)
		if !containsImage(usedImages, imageWithNamespace) {
			images = append(images, imageWithNamespace)
			p.forgetScan(imageWithNamespace.String())

			slog.Debug("Image marked for removal", "image", imageWithNamespace.String())

		}
	}

	if len(images) > 0 {
		for _, t := range p.Targets {
			t.Remove(images)
		}
	}
}

func (p *Processor) runInformerAsync(informer cache.SharedIndexInformer, namespaces *kubernetes.NamespaceFilter) {
	stop := make(chan struct{})
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		run := true
		for run {
			sig := <-sigs
			switch sig {
			case syscall.SIGTERM, syscall.SIGINT:
				slog.Info("Received signal to stop", "signal", sig)
				close(stop)
				run = false
			}
		}
	}()

	go func() {

		slog.Info("Start pod-informer")
		informer.Run(stop)
		slog.Info("Pod-informer has stopped")
		os.Exit(0)
	}()

	go func() {
		slog.Info("Wait for cache to be synced")
		if !cache.WaitForCacheSync(stop, informer.HasSynced) {
			slog.Error("Timed out waiting for the cache to sync")
			panic("Timed out waiting for the cache to sync")
		}

		slog.Info("Finished cache sync")
		pods := informer.GetStore().List()
		missingPods := make([]kubernetes.PodInfo, 0)

		podInfos := make([]kubernetes.PodInfo, 0, len(pods))
		for _, po := range pods {
			pod := po.(*corev1.Pod)
			if !namespaces.Selected(pod.Namespace) {
				continue
			}

			slog.Debug("Pod found", "pod", pod.Name, "namespace", pod.Namespace)
			podInfos = append(podInfos, p.K8s.ExtractPodInfos(*pod))
		}

		for _, t := range p.Targets {
			targetImages, err := t.LoadImages()

			if err != nil {
				slog.Error("Failed to load images from target", "err", err)
				continue
			}

			missing, allImages := podsMissingInTarget(podInfos, targetImages)
			missingPods = append(missingPods, missing...)

			// check for images which need to be deleted
			removableImages := make([]kubernetes.ImageInNamespace, 0)
			for _, t := range targetImages {
				slog.Debug("Checking image for removal", "image", t.String())
				if !containsImage(allImages, t) {
					removableImages = append(removableImages, t)
					p.forgetScan(t.String())

					slog.Debug("Image marked for removal", "image", t.String())
				}
			}

			if len(removableImages) > 0 {
				slog.Info("Remove images from target", "amount", len(removableImages))
				t.Remove(removableImages)
			}
		}

		if len(missingPods) > 0 {
			slog.Info("Execute initial scans on missing pods", "amount", len(missingPods))
			// no cleanup afterwards: pods started during the scans are not part of the
			// snapshot, so their images would be removed again
			for _, pod := range missingPods {
				p.scanPod(pod)
			}
		}

		slog.Info("Finished initial scan")
	}()
}
