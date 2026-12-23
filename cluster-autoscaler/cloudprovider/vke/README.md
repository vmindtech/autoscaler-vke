# Cluster Autoscaler for VKE

The cluster autoscaler for VKE scales worker nodes within a VKE Kubernetes
cluster node group by calling the VKE control-plane API.

Authentication uses OpenStack application credentials (Keystone). The API base
URL is taken from the `VKE_URL` environment variable.

## Configuration

Pass a JSON cloud config with `--cloud-config`:

```json
{
  "cluster_id": "<cluster-uuid>",
  "tenant_id": "<openstack-project-id>",
  "application_key": "<application-credential-id>",
  "application_secret": "<application-credential-secret>",
  "openstack_auth_url": "https://example.com:5000/v3"
}
```

| Field | Description |
| --- | --- |
| `cluster_id` | VKE cluster UUID |
| `tenant_id` | OpenStack project / tenant ID |
| `application_key` | OpenStack application credential ID |
| `application_secret` | OpenStack application credential secret |
| `openstack_auth_url` | Keystone auth URL |
| `node_pools_cache_ttl_seconds` | Optional. How long a node pool listing is reused: 0 to 300, default 30. 0 lists the node pools on every loop |
| `nodes_cache_ttl_seconds` | Optional. How long the node listing of a pool is reused: 0 to 300, default 60. 0 lists the nodes every time they are needed |

Also set:

```bash
export VKE_URL=https://vke-api.example.com
```

Example manifests live under [`examples/`](./examples).

Apply order:

```bash
kubectl apply -f examples/cluster-autoscaler-secret.yaml
kubectl apply -f examples/cluster-autoscaler-deployment.yaml
```

Replace placeholders in the secret before applying. Use your own Cluster Autoscaler image that includes the VKE provider (or build with `BUILD_TAGS=vke`).

## Behavior

- Node groups (node pools) are discovered from the VKE API on `Refresh()`, at most once per `node_pools_cache_ttl_seconds`. For 60 seconds after the autoscaler adds or deletes a node, every `Refresh()` lists them.
- Changes made outside the autoscaler (node pool sizes and limits, added or removed nodes) are therefore seen with a short delay.
- A node that belongs to no node pool triggers a listing of all node pools at most every 30 seconds.
- If the nodes of a pool cannot be listed, the last listing is used for up to 5 minutes and the API is tried again after 10 seconds.
- The number of VKE API calls is logged every 5 minutes.
- Scale-up adds nodes with the VKE nodegroup add API.
- Scale-down deletes specific nodes with the VKE nodegroup node delete API.
- Node `ProviderID` values are expected in `openstack:///<instance-id>` form.
- A server that does not join the cluster within `--max-node-provision-time` (15 minutes by default) is deleted, whether the autoscaler or somebody else added it. The time starts when the autoscaler first sees the server and restarts with the autoscaler. This also applies to a server whose Kubernetes node object was deleted. Exceptions:
  - Servers of a node pool at its minimum size are kept, because the VKE API refuses to go below it.
  - Control plane servers are kept.
  - A server is kept if a Kubernetes node may be running on it. This is the case while a node without an `openstack://` `ProviderID` cannot be matched to another server, so the OpenStack cloud controller manager must be running.
- When upgrading from a version without this deletion, all existing servers that never joined are deleted about 15 minutes after the upgrade, down to the minimum size of their node pool. Check first that no server is outside the cluster on purpose.
- Node group auto-provisioning is not supported yet.

## Kubernetes versions

One image runs on clusters of different Kubernetes versions. At startup the autoscaler checks what the cluster offers and continues without the following, instead of waiting for it forever:

- **Dynamic resource allocation (DRA):** needs the `resource.k8s.io/v1` API, which Kubernetes serves since 1.34. Without it, no nodes are added for pods that use DRA, and nodes that run such pods are not removed. Other pods, including those that request GPUs as `nvidia.com/gpu`, are not affected.
- **Permissions:** the cluster role should allow `list` and `watch` on `resourceclaims`, `resourceslices` and `deviceclasses` in `resource.k8s.io`, and on `volumeattachments` in `storage.k8s.io`. See the [example](examples/cluster-autoscaler-deployment.yaml). A missing permission is logged as a warning. Without the first three, DRA is not supported either. Without the last one, the volume limit of a node may be calculated too high.

The check itself uses API discovery and `selfsubjectaccessreviews`, which Kubernetes allows to every service account by default. The autoscaler exits if it gets no answer.

The check runs once, and upgrading the control plane does not restart the autoscaler. Restart it as a step of the upgrade to 1.34, and after changing the permissions.

## Development

From the `cluster-autoscaler` directory:

```bash
# Full binary (includes VKE among other providers)
make build

# VKE-only binary
BUILD_TAGS=vke make build

# Unit tests for this provider
go test ./cloudprovider/vke/...
```

VKE is registered via `cloudprovider/router` blank imports and `builder.RegisterCloudProvider` in `init()`.

Build an image:

```bash
make build-in-docker
docker build -t <your-registry>/cluster-autoscaler:dev .
```
