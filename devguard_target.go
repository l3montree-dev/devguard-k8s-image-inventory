package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/l3montree-dev/devguard/pkg/devguard"
	parser "github.com/novln/docker-parser"
	"golang.org/x/sync/errgroup"

	libk8s "github.com/ckotzbauer/libk8soci/pkg/oci"
	"github.com/l3montree-dev/devguard-k8s-image-inventory/kubernetes"
)

const maxConcurrentDeletes = 10

type DevGuardTarget struct {
	projectPath string
	token       string
	tags        []string
	client      *devguard.HTTPClient
}

type DevGuardRequest struct {
	Verb                       string          `json:"verb"`
	ProjectExternalEntityID    string          `json:"projectExternalEntityId"`
	ProjectName                string          `json:"projectName"`
	ProjectDescription         string          `json:"projectDescription,omitempty"`
	SubProjectExternalEntityID string          `json:"subProjectExternalEntityId,omitempty"`
	SubProjectName             string          `json:"subProjectName,omitempty"`
	SubProjectDescription      string          `json:"subProjectDescription,omitempty"`
	AssetExternalEntityID      string          `json:"assetExternalEntityId"`
	AssetName                  string          `json:"assetName"`
	AssetDescription           string          `json:"assetDescription,omitempty"`
	AssetVersionName           string          `json:"assetVersionName,omitempty"`
	Artifact                   string          `json:"artifact,omitempty"`
	Sbom                       json.RawMessage `json:"sbom,omitempty"`
}

type projectAssetsResponse struct {
	ProjectExternalEntityID string `json:"projectExternalEntityId"`
	ProjectName             string `json:"projectName"`
	SubProjects             []struct {
		SubProjectExternalEntityID string `json:"subProjectExternalEntityId,omitempty"`
		SubProjectName             string `json:"subProjectName,omitempty"`
		SubProjectDescription      string `json:"subProjectDescription,omitempty"`
		Assets                     []struct {
			AssetExternalEntityID string `json:"assetExternalEntityId"`
			AssetName             string `json:"assetName"`
			AssetVersions         []struct {
				AssetVersionName string   `json:"assetVersionName"`
				Artifacts        []string `json:"artifacts"`
			} `json:"assetVersions,omitempty"`
		} `json:"assets"`
	} `json:"subProjects,omitempty"`
	Assets []struct {
		AssetExternalEntityID string `json:"assetExternalEntityId"`
		AssetName             string `json:"assetName"`
		AssetVersions         []struct {
			AssetVersionName string   `json:"assetVersionName"`
			Artifacts        []string `json:"artifacts"`
		} `json:"assetVersions,omitempty"`
	} `json:"assets"`
}

func NewDevGuardTarget(token, projectURL string, tags []string) *DevGuardTarget {
	// get the base from the projectURL
	u, err := url.Parse(projectURL)
	if err != nil {
		panic("Failed to parse DevGuard project URL: " + err.Error())
	}

	client, err := devguard.NewHTTPClient(token, u.Scheme+"://"+u.Host)
	if err != nil {
		panic("Failed to create DevGuard HTTP client: " + err.Error())
	}
	// check if the token is valid
	ctx, cancel := context.WithTimeout(context.TODO(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", "/api/v1/whoami", nil)
	resp, err := client.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		panic("Failed to validate DevGuard token: " + err.Error())
	}

	return &DevGuardTarget{
		projectPath: u.Path,
		token:       token,
		tags:        tags,
		client:      client,
	}
}

func (g *DevGuardTarget) LoadImages() ([]kubernetes.ImageInNamespace, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", g.projectPath, nil)
	if err != nil {
		return nil, err
	}

	resp, err := g.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, errors.New("failed to load images from DevGuard: " + resp.Status)
	}

	var assets []projectAssetsResponse
	if err := json.NewDecoder(resp.Body).Decode(&assets); err != nil {
		return nil, err
	}

	return flattenProjectAssets(assets), nil
}

func flattenProjectAssets(assets []projectAssetsResponse) []kubernetes.ImageInNamespace {
	result := make([]kubernetes.ImageInNamespace, 0)
	for _, a := range assets {
		for _, asset := range a.Assets {
			for _, version := range asset.AssetVersions {
				for _, artifact := range version.Artifacts {
					result = append(result, kubernetes.ImageInNamespace{
						Namespace:     a.ProjectExternalEntityID,
						ContainerName: asset.AssetName,
						Image: &libk8s.RegistryImage{
							ImageID: buildImageNameFromArtifact(artifact),
							Image:   buildImageNameFromArtifact(artifact),
						},
					})
				}
			}
		}
		for _, sp := range a.SubProjects {
			for _, asset := range sp.Assets {
				for _, version := range asset.AssetVersions {
					for _, artifact := range version.Artifacts {
						result = append(result, kubernetes.ImageInNamespace{
							Namespace:      a.ProjectExternalEntityID,
							ControllerName: &sp.SubProjectName,
							ContainerName:  asset.AssetName,
							Image: &libk8s.RegistryImage{
								Image:   buildImageNameFromArtifact(artifact),
								ImageID: buildImageNameFromArtifact(artifact),
							},
						})
					}
				}
			}
		}
	}
	return result
}

func buildArtifactName(image *libk8s.RegistryImage) string {
	if strings.HasPrefix(image.Image, "pkg:oci/") {
		return image.Image
	}

	imageRepo, tag, shortName, err := getRepoWithVersion(image)
	if err != nil {
		slog.Error("Could not parse image!!!", "image", image.Image)
		return image.Image
	}
	if tag == "" {
		tag = "latest"
	}
	name := shortName
	if idx := strings.LastIndex(shortName, "/"); idx >= 0 {
		name = shortName[idx+1:]
	}
	return "pkg:oci/" + name + "@" + tag + "?repository_url=" + imageRepo
}

func buildImageNameFromArtifact(artifact string) string {
	if !strings.HasPrefix(artifact, "pkg:oci/") {
		return artifact
	}
	parts := strings.SplitN(artifact, "@", 2)
	if len(parts) != 2 {
		return artifact
	}
	p := strings.SplitN(parts[1], "?repository_url=", 2)
	if len(p) != 2 {
		return artifact
	}
	digest := p[0]
	repo := p[1]
	if strings.HasPrefix(digest, "sha256:") {
		return repo + "@" + digest
	}
	return repo + ":" + digest
}

func buildSbomPayload(ctx *TargetContext) DevGuardRequest {
	payload := DevGuardRequest{
		Verb:                    "update",
		ProjectExternalEntityID: ctx.Pod.PodNamespace,
		ProjectName:             ctx.Pod.PodNamespace,
		ProjectDescription:      "Namespace",
		// DevGuard moves an existing asset if its id is reported again, so the id has to be unique across namespaces
		AssetExternalEntityID: ctx.Pod.PodNamespace + "/" + ctx.Container.Name,
		AssetName:             ctx.Container.Name,
		AssetVersionName:      "latest",
		Artifact:              buildArtifactName(ctx.Image),
		Sbom:                  json.RawMessage(ctx.Sbom),
	}
	if kubernetes.IsWorkloadOwner(ctx.Pod.OwnerReferences.Kind) {
		payload.SubProjectExternalEntityID = ctx.Pod.PodNamespace + "/" + ctx.Pod.OwnerReferences.Name
		payload.AssetExternalEntityID = payload.SubProjectExternalEntityID + "/" + ctx.Container.Name
		payload.SubProjectName = ctx.Pod.OwnerReferences.Name
		payload.SubProjectDescription = ctx.Pod.OwnerReferences.Kind
		payload.AssetDescription = "container"
	} else {
		payload.AssetDescription = "container controlled by " + ctx.Pod.OwnerReferences.Kind + " " + ctx.Pod.OwnerReferences.Name
	}
	return payload
}

func buildDeletePayload(img kubernetes.ImageInNamespace) DevGuardRequest {
	controllerID := ""
	assetID := img.Namespace + "/" + img.ContainerName
	if img.ControllerName != nil {
		controllerID = img.Namespace + "/" + *img.ControllerName
		assetID = controllerID + "/" + img.ContainerName
	}
	return DevGuardRequest{
		Verb:                       "delete",
		ProjectExternalEntityID:    img.Namespace,
		ProjectName:                img.Namespace,
		SubProjectExternalEntityID: controllerID,
		AssetExternalEntityID:      assetID,
		AssetName:                  img.ContainerName,
		AssetVersionName:           "latest",
		Artifact:                   buildArtifactName(img.Image),
	}
}

func (g *DevGuardTarget) post(payload DevGuardRequest) error {
	jsonBody, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", g.projectPath, strings.NewReader(string(jsonBody)))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := g.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("devguard responded with %s: %s", resp.Status, body)
	}
	return nil
}

func (g *DevGuardTarget) ProcessSbom(ctx *TargetContext) error {
	if ctx.Sbom == "" {
		slog.Info("Empty SBOM - skip image", "image", ctx.Image.ImageID)
		return nil
	}

	slog.Info("Sending SBOM to DevGuard", "Namespace", ctx.Pod.PodNamespace, "Container", ctx.Container.Name)

	if err := g.post(buildSbomPayload(ctx)); err != nil {
		slog.Error("Could not upload SBOM", "err", err)
		return err
	}

	slog.Info("Uploaded SBOM to DevGuard", "Namespace", ctx.Pod.PodNamespace, "Container", ctx.Container.Name)
	return nil
}

func (g *DevGuardTarget) Remove(images []kubernetes.ImageInNamespace) error {
	var group errgroup.Group
	group.SetLimit(maxConcurrentDeletes)

	for _, img := range images {
		group.Go(func() error {
			slog.Info("Deleting asset", "Namespace", img.Namespace, "Container", img.ContainerName)

			err := g.post(buildDeletePayload(img))
			if err != nil {
				slog.Error("could not delete asset", "Namespace", img.Namespace, "Container", img.ContainerName, "err", err)
			}
			return err
		})
	}

	return group.Wait()
}

func getRepoWithVersion(image *libk8s.RegistryImage) (string, string, string, error) {
	imageRef, err := parser.Parse(image.Image)
	if err != nil {
		slog.Error("Could not parse image", "image", image.Image)
		return "", "", "", err
	}

	return imageRef.Repository(), imageRef.Tag(), imageRef.ShortName(), nil
}
