# Unified Dashboard on Kubernetes

For a release with a matching Dashboard build, set the image version once.
The example below uses the managed Higress gateway and an existing private
values file containing the model credentials, model ID and storage settings.

```yaml
global:
  imageTag: v1.3.2-preview
gateway:
  publicURL: https://agents.example.org
unifiedEntry:
  enabled: true
  externalURL: https://agents.example.org
dashboard:
  enabled: true
```

Expose the gateway Service (higress-gateway, port 80) through your TLS ingress.
Preserve the host and paths including /dashboard/, /api/ and /_matrix/.
The Dashboard is internal and uses the release's -unified image built for
/dashboard. The gateway forwards the complete path. Do not configure a
second unifiedEntry.dashboardURL. For an independently deployed Dashboard,
leave dashboard.enabled off and set unifiedEntry.dashboardURL instead.
External gateway operators must configure their own routes.

Keep the same release name and namespace during upgrades. Helm reuses the
session Secret from the cluster. For offline rendering or GitOps, supply
dashboard.existingSecret with a stable DASHBOARD_SESSION_SECRET key containing
64 random hexadecimal characters. No controller administrator token or
Kubernetes service account token is required by the Dashboard.

Use a gateway-backed model for Kubernetes. Native subscription login requires
Docker account isolation. Publishing a Harness image alone does not enable
that login flow. Before upgrading, review the CRD changes in crds/ and
apply them separately with your cluster administrator. Helm does not update
existing CRDs during upgrades. Check explicit component tag overrides in
your values and images pinned on existing Manager and Worker resources.
