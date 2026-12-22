# Provisioning

On a **fresh cluster**, install Talos, bootstrap etcd once, seed 1Password Connect and run `provision/core/install.sh`. The script installs networking and Argo CD, then creates **one** root Application. After that, change the cluster through Git, not by rerunning the installer.

Run the commands from the repository root using Bash, `talhelper`, `talosctl`, the 1Password CLI (`op`), `kubectl`, Kustomize, Helm, and [Mike Farah's `yq` v4](https://github.com/mikefarah/yq). Use the revision intended for deployment: Argo CD reads the public GitHub repository's default branch, not your working tree.

## Prepare the nodes

Review `provision/talos/talconfig.yaml` before writing any disks. The three control planes are `nuc-1` through `nuc-3` (`192.168.3.11`–`.13`), and `nuc-4` and `nuc-5` are workers (`.14` and `.15`). Reserve those addresses with DHCP, check the install disk **on each node**, and make sure the network supports the configured MTU. Keep firmware current, especially on the Crucial MX500 SSDs used for Ceph.

Make `talos.btkostner.network` resolve to the control planes from the provisioning host, independently of cluster DNS. The Kubernetes endpoint is `https://talos.btkostner.network:6443`. Boot the nodes into maintenance mode using the Talos ISO matching `talosVersion`. Plan for at least three schedulable nodes after Cilium starts. Argo CD's HA replicas require them.

## Generate and apply Talos configuration

Sign in to 1Password and retrieve the saved cluster secrets. For a completely new cluster identity, use `talhelper gensecret > talsecret.yaml` **instead** of `op read` and back up the result securely. Never regenerate secrets for an existing cluster.

```sh
cd provision/talos
umask 077
test -s talsecret.yaml || op read 'op://Infrastructure/Talos Secrets/secrets.yaml' > talsecret.yaml
talhelper genconfig
talhelper gencommand apply --extra-flags=--insecure
```

The last command **prints** the per-node `talosctl apply-config` commands. Review and run each printed command from this directory, only against unconfigured nodes in maintenance mode. Each uses its own `clusterconfig/btkostner.network-nuc-*.yaml`. Protect these files and the generated `clusterconfig/talosconfig`.

Once the control planes have rebooted into their installed configurations, bootstrap etcd **once on one control plane**. Wait for the Kubernetes API to start before fetching the kubeconfig:

```sh
export TALOSCONFIG="$PWD/clusterconfig/talosconfig"
talosctl bootstrap --nodes 192.168.3.11
talosctl kubeconfig --nodes 192.168.3.11 --force-context-name admin@btkostner
cd ../..
kubectl --context admin@btkostner cluster-info
kubectl --context admin@btkostner get nodes
```

Verify the context points to the fresh cluster before proceeding. Both install scripts target `admin@btkostner`. Nodes can be `NotReady` at this point: Talos disables the default CNI and kube-proxy and exposes the API locally through KubePrism on port `7445`. Do not wait for pod networking before installing Cilium.

## Installing 1Password authentication

Check the account and item references in `provision/1password/install.sh`. It **reads** the existing `Infrastructure/1Password Connect` token and credentials file; it does not provision a Connect account or create a vault item. Run it once to create the `external-secrets` namespace and `op-credentials` Secret. Use a private temporary directory because the script writes both values to its working directory:

```sh
(
  set -e
  installer="$PWD/provision/1password/install.sh"
  work="$(mktemp -d)"
  trap 'rm -rf "$work"' EXIT
  cd "$work"
  "$installer"
)
```

Argo CD will install Connect and External Secrets Operator. The public repository can be cloned before the `argocd-github` password is synced from the `Infrastructure` vault. A private fork would need repository credentials before handoff.

## Install networking and hand off to Argo CD

Preview and validate the actual bootstrap manifests without contacting Kubernetes. The render includes TLS secrets, so keep the output private:

```sh
set -o pipefail
provision/core/install.sh --render | kubeconform -strict -ignore-missing-schemas -summary
```

For the live install, run:

```sh
provision/core/install.sh
```

The installer renders the existing GitOps sources, then applies them in order:

1. Establish Gateway API CRDs from `cluster/crds`, then install Cilium from `cluster/kube-system/cilium`. Wait for the operator to install Cilium's BGP and load-balancer CRDs, and for the Cilium DaemonSet to roll out, before applying the BGP and pool resources.
2. Create `argocd` from `cluster/namespaces.yaml`, establish the Argo CD CRDs and install the HA controllers and configuration from `cluster/argocd/argo-cd`. Wait for the repository server and both reconciliation controllers. GitOps supplies the HTTPRoute and ExternalSecret.
3. Create the `application-sets` Application from that same render. **This is the handoff.** It syncs `cluster/argocd/application-sets`, which defines the `crds` and `namespaces` Applications (wave 0) and the `applications` ApplicationSet (wave 1).

The ApplicationSet discovers `cluster/*/*/kustomization.yaml`, excluding its own directory. It brings Cilium and Argo CD under GitOps management along with the remaining workloads. There is no separate `cluster/core` overlay to maintain.

## Verify reconciliation

```sh
kubectl --context admin@btkostner get nodes
kubectl --context admin@btkostner -n argocd get applications.argoproj.io application-sets crds namespaces
kubectl --context admin@btkostner -n argocd get applicationsets.argoproj.io applications
kubectl --context admin@btkostner -n argocd get applications.argoproj.io
kubectl --context admin@btkostner get clustersecretstore onepassword
```

Expect ready nodes, a `Synced` root, generated Applications including `cilium` and `argo-cd`, and eventually a ready `onepassword` store. The installer does not wait for every workload. If the root fails to sync, inspect `kubectl --context admin@btkostner -n argocd describe application application-sets` for repository or render errors. If a child reports a missing API, check its provider's sync and CRDs, then retry that Application in Argo CD once the dependency is ready.
