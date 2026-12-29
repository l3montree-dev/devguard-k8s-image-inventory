# devguard-k8s-image-inventory

> A daemon that runs inside your Kubernetes cluster, watches all pods, generates a CycloneDX SBOM for each container image using Trivy, and reports it to [DevGuard](https://main.devguard.org).

[![CI](https://github.com/l3montree-dev/devguard-k8s-image-inventory/actions/workflows/devguard.yml/badge.svg)](https://github.com/l3montree-dev/devguard-k8s-image-inventory/actions/workflows/devguard.yml)

## Documentation

📖 **[https://docs.devguard.org/how-to-guides/integrations/kubernetes-devguard-integration/](https://docs.devguard.org/how-to-guides/integrations/kubernetes-devguard-integration/)**

Installation, configuration reference, and usage examples are maintained there.

## Multiple clusters

The last segment of `devGuardProjectURL` (`.../external/<provider-id>`) identifies the cluster. It has to be unique on the whole DevGuard instance, across all organizations. Clusters sharing a provider id take over each other's projects and assets (in the same org).

## Trivy Configuration

The container image sets `TRIVY_CONFIG=/etc/devguard/trivy.yaml`. Mount a ConfigMap to that path to customize Trivy's behavior without changing any flags:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: trivy-config
data:
  trivy.yaml: |
    severity:
      - HIGH
      - CRITICAL
    skip-update: true
```

Then mount it in the deployment:

```yaml
volumeMounts:
  - name: trivy-config
    mountPath: /etc/devguard
volumes:
  - name: trivy-config
    configMap:
      name: trivy-config
```

## Development

```bash
go build ./...
go test ./...
```

## License

[MIT](LICENSE)

This project is based on the [sbom-operator](https://github.com/ckotzbauer/sbom-operator) project.
