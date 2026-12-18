# koujouo

koujouo is a Kubernetes operator that hosts headless [Factorio](https://www.factorio.com/)
servers. It introduces the `FactorioServer` custom resource.

## Description

A `FactorioServer` runs exactly one Factorio headless server. For each one the
controller creates a StatefulSet with a single replica of an **agent**, a small
process that is shipped in the controller image. The agent and the controller
talk over Cap'n Proto RPC on plain TCP (port 9550). The transport is not
encrypted, so the NetworkPolicy around the agent Pod stays (see Known
limitations), and every state-changing call — `configure`, `stop`, `upgrade` —
carries the RPC token of the server, which the agent verifies against the token
file it mounts. `status` needs no token: it reports the versions and the player
count only.

The agent:

- downloads the Factorio game binary of `spec.gameVersion` onto the save
  PersistentVolumeClaim, so neither the agent image nor the cluster nodes carry
  the game binary (the image can be published to a public registry). The build
  cache survives Pod replacements and suspensions with the world. When
  `spec.gameVersion` is omitted, the controller resolves the latest stable
  release from factorio.com and follows new stable releases automatically,
- starts the game as a child process and forwards its log,
- sends a Discord message when a player joins or leaves the game,
- stops the game gracefully: it warns the players over RCON, waits up to
  `spec.leaveTimeoutSeconds` for them to leave, then sends SIGINT so Factorio
  writes the save file,
- uploads the save file to S3-compatible storage every
  `spec.backup.intervalSeconds` (5 minutes by default), skips a save that did not
  change since the last successful upload, and deletes the backups beyond
  `spec.backup.retentionCount` when it is set,
- replaces its own binary with `execve(2)` when the controller ships a newer one,
  without stopping the game.

The save data, the agent state and the downloaded game builds live on a
PersistentVolumeClaim that you create yourself. The controller never creates
or deletes it, so the world survives suspension and reinstallation. The game
settings are read from ConfigMaps and Secrets by the controller and handed to
the agent over RPC; they are not mounted into the Pod.
The one Secret the agent Pod mounts is the controller's own RPC token,
`<FactorioServer name>-agent-token`, read-only at `/var/run/koujouo`: the
controller creates it for every server and keeps the token it holds. The agent
compares the token of each `configure`, `stop` and `upgrade` call with that
file on every call, so a client has to know the token to change anything, and a
recreated Secret reaches the agent without a restart. The token never appears in
a log, an error or the status.

## Getting Started

### Prerequisites
- Docker, [Kind](https://kind.sigs.k8s.io/), `kubectl` and `helm` for the
  [quick start](#quick-start-on-kind); the dev shell below provides the last
  three
- [Nix](https://nixos.org/) with flake support — provides Go, kubectl, and all
  the other development tools via `nix develop`
- docker version 17.03+ (to load and push images)
- Access to a Kubernetes cluster.
- A StorageClass that can bind a `ReadWriteOnce` volume. The agent Pod runs as
  a non-root user (uid 65532) and sets `fsGroup`, so the volume becomes
  writable for it.
- The agent Pod needs outbound access to `factorio.com` to download the game
  (about 61 MB per version). When a `FactorioServer` omits `spec.gameVersion`,
  the manager Pod also needs outbound HTTPS access to `factorio.com` to resolve
  the latest stable release.

### Quick start on Kind

This walkthrough goes from an empty machine to a running Factorio server that
your local Factorio client can join: a Kind cluster, the operator installed
with the Helm chart, one `FactorioServer`, and a NodePort Service that carries
the game traffic to your host.

Everything runs on one machine and is meant for trying the operator out; see
[To Deploy on the cluster](#to-deploy-on-the-cluster) for a real cluster.

**1. Enter the dev shell.** It provides `kind`, `kubectl`, `helm` and the
Kubernetes tools the image build needs:

```sh
nix develop
```

**2. Create a Kind cluster that publishes UDP 30000.**

Kind runs the "nodes" in Docker containers, and a NodePort is only opened
inside the container network. To reach the game on `localhost`, the cluster has
to be created with a port mapping; it cannot be added afterwards.

```sh
cat > /tmp/koujouo-kind.yaml <<'EOF'
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
  - role: control-plane
    extraPortMappings:
      - containerPort: 30000
        hostPort: 30000
        protocol: UDP
EOF

kind create cluster --name koujouo --config /tmp/koujouo-kind.yaml
```

Everything below is applied to this cluster, because `kind create cluster`
points `kubectl` at it. The cluster name (`koujouo`) is only there to delete it
in step 9.

**3. Build the image and load it into the cluster.**

The agent ships in the manager image, so one image serves both. Kind cannot
pull an image that exists only in your local Docker daemon: build it, load it
into the cluster, and give it a name the chart can refer to. The flake only
sees git-tracked files, so `git add` your changes first. `make docker-build`
builds `.#dockerImage` with Nix, loads the archive into Docker and re-tags it;
it writes the Nix output to `result`, which git ignores.

```sh
export IMG=example.com/koujouo:dev

make docker-build IMG=${IMG}
kind load docker-image ${IMG} --name koujouo
```

**4. Install the operator.**

```sh
helm upgrade --install koujouo charts/koujouo -n koujouo-system --create-namespace \
  --set image.repository=example.com/koujouo --set image.tag=dev
```

`image.pullPolicy` defaults to `IfNotPresent`, so the kubelet uses the image you
loaded instead of trying to pull it from `example.com`. The two `--set` values
are the repository and the tag of `${IMG}`, split at the colon. The chart
installs the CRD, the RBAC, the configuration ConfigMap and the manager
Deployment, and passes its image to the agent Pods (config key
`controllerImage`). Check that the manager came up:

```sh
kubectl -n koujouo-system rollout status deployment/koujouo-controller-manager
```

**5. Create the objects a `FactorioServer` refers to.**

The only object a `FactorioServer` needs is a PersistentVolumeClaim for the
saves; Kind's default StorageClass (`standard`, local-path) binds it. A Secret
is optional (`spec.notification`, `spec.backup`, `spec.downloadCredentials`),
and so is a ConfigMap: without `spec.gameConfig` the agent writes a minimal
`config.ini` of its own.

```sh
kubectl create namespace koujouo

kubectl apply -n koujouo -f - <<'EOF'
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: factorio-saves
spec:
  accessModes: ["ReadWriteOnce"]
  resources:
    requests:
      storage: 1Gi
EOF
```

**6. Create the `FactorioServer`.**

The only required field is the PVC; everything else is optional. Set
`gameVersion` to pin a release, or leave it out to follow the latest stable
release from factorio.com:

```sh
kubectl apply -n koujouo -f - <<'EOF'
apiVersion: koujouo.anqou.net/v1
kind: FactorioServer
metadata:
  name: factorio
spec:
  # Omit gameVersion to use the latest stable release.
  gameVersion: "2.1.25"
  savePersistentVolumeClaimName: factorio-saves
EOF
```

To change the game settings afterwards, add a ConfigMap with a `config.ini` and
point `spec.gameConfig` at it; no restart of the operator is involved, the next
30-second poll delivers the file:

```yaml
data:
  config.ini: |
    [path]
    read-data=__PATH__executable__/../../data
    write-data=/var/lib/koujouo

    [other]
    autosave-interval=5
    autosave-slots=3
```

The agent rewrites the `write-data` key of the `[path]` section to the save
directory (`config.saveDir`, `/var/lib/koujouo`) before the game starts, so the
autosaves always land on the PVC whatever the file says.
`read-data=__PATH__executable__/../../data` stays the placeholder the game
expands next to its binary.

The agent downloads Factorio 2.1.25 (about 61 MB) onto the save
PersistentVolumeClaim, creates a save there and starts the game. Watch it happen:

```sh
kubectl -n koujouo get factorioserver -w
```

The `STATUS` column walks through `Pending`, `Downloading` and `Running`:

```console
NAME       STATUS      VERSION   PLAYERS   AGE
factorio   Running     2.1.25    0         2m
```

`kubectl -n koujouo logs factorio-0 -c agent -f` shows the download, the save
creation and the game log. If the status stays on `Pending`, the Pod is
probably still pulling the image; `kubectl -n koujouo describe pod factorio-0`
says why.

**7. Expose the game with a Service.**

The operator creates no Service: a `FactorioServer` is a StatefulSet of agent
Pods, and reaching the game is left to a Service you manage. A NodePort
Service on port 30000, the port the Kind cluster publishes on your host,
completes the path:

```sh
kubectl apply -n koujouo -f - <<'EOF'
apiVersion: v1
kind: Service
metadata:
  name: factorio
spec:
  type: NodePort
  selector:
    koujouo.anqou.net/factorioserver: factorio
  ports:
    - name: game
      protocol: UDP
      port: 34197
      nodePort: 30000
EOF
```

The selector is the label the controller puts on every object of a
`FactorioServer`, with the name of the server as its value. Check that the
Service found the Pod:

```sh
kubectl -n koujouo get endpointslice -l kubernetes.io/service-name=factorio
```

`ENDPOINTS` lists the Pod IP and `34197`; an empty list means the selector does
not match (the Pod is not running, or the label value is not the server name).

**8. Join from the Factorio client.**

Start Factorio, choose *Multiplayer* → *Connect to address*, and enter:

```
localhost:30000
```

The game port is UDP, so `lsof -i :30000` is the wrong check: Docker publishes
a UDP mapping with its userland proxy or with a DNAT rule rather than a socket
that `lsof` lists for the container. Test the path with the game itself, or
work down the chain when the client cannot connect:

1. `kubectl -n koujouo get factorioserver factorio` reports `Running`.
2. `kubectl -n koujouo get endpointslice -l kubernetes.io/service-name=factorio`
   lists the Pod IP under `ENDPOINTS`.
3. `kubectl -n koujouo logs factorio-0 -c agent` holds `Started Factorio`.
4. `docker port koujouo-control-plane` shows `30000/udp -> 0.0.0.0:30000`.

A firewall on the host, or Docker Desktop on macOS and Windows, can still block
the host port; on Linux, `ss -lunp | grep 30000` shows the proxy socket Docker
opened when it runs one.

**9. Tear it down.**

```sh
helm uninstall koujouo -n koujouo-system
kubectl delete crd factorioservers.koujouo.anqou.net
kind delete cluster --name koujouo
```

The CRD carries `helm.sh/resource-policy: keep`, so `helm uninstall` leaves it
behind and the last command deletes it explicitly. Deleting the Kind cluster
discards the PVC and the save with it; on a real cluster the PVC outlives the
`FactorioServer` on purpose.

### To Deploy on the cluster
**Build and push your image to the location specified by `IMG`:**

```sh
make docker-build docker-push IMG=<some-registry>/koujouo:tag
```

**NOTE:** This image ought to be published in the personal registry you specified.
And it is required to have access to pull the image from the working environment.
Make sure you have the proper permission to the registry if the above commands don’t work.

**Install the CRD, the RBAC and the manager with the Helm chart:**

```sh
helm upgrade --install koujouo charts/koujouo -n koujouo-system --create-namespace \
  --set image.repository=<some-registry>/koujouo --set image.tag=tag
```

The chart in [`charts/koujouo`](charts/koujouo) holds the `FactorioServer` CRD,
the RBAC, the configuration ConfigMap and the manager Deployment. It creates no
Namespace itself: the command above creates `koujouo-system`, and the chart
installs into the namespace of the release. Its
[`values.yaml`](charts/koujouo/values.yaml) lists the settings you can
override. The CRD carries the `helm.sh/resource-policy: keep` annotation, so
`helm uninstall` leaves it (and the `FactorioServer`s it holds) behind.

> **NOTE**: If you encounter RBAC errors, you may need to grant yourself cluster-admin
privileges or be logged in as admin.

The manager reads its configuration from `/etc/koujouo/manager.yaml`, which the
Deployment mounts from the ConfigMap the chart writes (see
[Configuration](#configuration)). The image also runs the agent Pods: the chart
puts its own image into `controllerImage` there.

**Create a server**

A `FactorioServer` refers to three things that you create first:

| Object | Used for |
| --- | --- |
| PersistentVolumeClaim | the save data (`.spec.savePersistentVolumeClaimName`) |
| ConfigMap | `config.ini` and the server whitelist (`.spec.gameConfig`) |
| Secret | the Discord webhook URLs, the S3 credentials and, for experimental or old builds, the Factorio download credentials |

The samples in [`examples/`](examples/) show all of them; see
[`examples/README.md`](examples/README.md) for the order. Edit the placeholders
in `examples/secret.yaml` and, if your cluster has no default StorageClass, set
`storageClassName` in `examples/pvc.yaml`. Then apply them:

```sh
kubectl apply -n <namespace> -f examples/pvc.yaml
kubectl apply -n <namespace> -f examples/configmap.yaml -f examples/secret.yaml
kubectl apply -n <namespace> -f examples/factorioserver.yaml
```

`.spec.gameConfig` is optional: leave it out and the agent writes a minimal
`config.ini` of its own, so a `FactorioServer` with only the required fields
starts a default server. The `write-data` path of the delivered `config.ini` is
rewritten to the save directory either way (config key `saveDir`,
`/var/lib/koujouo` by default), so the autosaves land on the save volume.

`spec.notification.discordWebhookURL` and `spec.notification.discordWebhookURLs`
select Secret keys that hold Discord webhook URLs. Both fields are optional and
may be used together: every notification — a player joining or leaving, `Server
suspended`, `Server resumed` — is posted to every selected URL. An empty URL is
ignored and a duplicated URL receives the message once. A failing webhook is
logged and does not stop the other webhooks, the game, or the reconcile.

`spec.backup.intervalSeconds` sets how often the agent uploads the save file, in
seconds (default 300, at least 60). Uploads also run once after every graceful
stop. The agent records the name, modification time and size of the uploaded
save file on the save volume and skips the upload while the newest save file is
unchanged (same name, modification time and size), both in the periodic loop and
after a stop; a changed save is uploaded on the next round. A changed bucket or
endpoint uploads again even when the save did not change.

`spec.backup.retentionCount` bounds the backups in the bucket: after each
successful upload the agent deletes the ones older than the newest
`retentionCount` objects below the `factorio-map-` prefix. Unset keeps every
backup, as it did before the field existed; the retention also needs
`s3:ListBucket` and `s3:DeleteObject` in addition to `s3:PutObject`, because the
previous upload only put objects. Use a bucket of the server's own: the prefix
is not namespaced, so another writer below it would have its objects deleted
when they are older than the retained backups. A failed delete is logged and
retried by the next upload of a changed save; it never fails the upload itself.

Editing a referenced ConfigMap or Secret takes effect without touching the
`FactorioServer`: every 30-second poll resolves the references, hashes the
configuration (`config.ini`, the whitelist, the Discord webhook URLs, the S3 and
download credentials, the leave timeout) into `status.observedConfigHash`, and
sends a `configure` when the hash changed. A ConfigMap, Secret or key that does
not exist yet is reported in the `ReferencedResourceMissing` condition and
retried every few seconds, so creating it afterwards needs no spec change
either.

The controller creates the StatefulSet, the agent downloads Factorio
`2.1.24`, creates a save and starts the server:

```console
$ kubectl get factorioserver
NAME                     STATUS    VERSION   PLAYERS   AGE
factorioserver-sample    Running   2.1.24    0         2m
```

The operator creates no Service. Players reach the game through a Service that
you manage yourself, selecting the Pod and forwarding UDP 34197.

**Change the game version**

Set `.spec.gameVersion`. The agent warns the players, waits for them to leave
(up to `.spec.leaveTimeoutSeconds`), saves, downloads the new release and
starts it. While it works, the status shows `Draining`, `Saving` and
`Downloading`.

When `.spec.gameVersion` is unset, the controller resolves `stable.headless` of
the factorio.com latest-releases API on every reconcile and follows it
automatically: a newly published stable release drains, saves, downloads and
restarts the game the same way. A failed lookup is reported in the
`GameVersionUnavailable` condition and retried every few seconds while a
running game keeps its version; the manager Pod needs outbound HTTPS access to
`factorio.com` for these servers. Set `.spec.gameVersion` to pin a release
instead.

**Suspend a server**

Set `.spec.suspend: true`. The agent stops the game gracefully, then the
controller deletes the StatefulSet. The PersistentVolumeClaim and the save
stay. Set it back to `false` to start the server again on the same save.

When Discord webhooks are configured, the controller posts `Server suspended` to
every selected webhook once the StatefulSet is deleted, and the agent posts
`Server resumed` to every selected webhook once the game runs again after the
suspension. Both posts are best effort: a failed notification is only logged and
never blocks the suspension or the resume, and one failing webhook does not stop
the others.

**Update the controller**

The agent binary ships in the controller image. When a newer controller image
is rolled out, the controller streams the new agent binary to the running agent,
which replaces itself in place. The game keeps running. For this to hold the
StatefulSet uses the `OnDelete` update strategy: its Pod is not replaced when
the image changes.

Any other change of the pod template replaces the Pod, and the game restarts
once. One such change is the read-only mount of the RPC token Secret at
`/var/run/koujouo`: the first reconcile that mounts it deletes the Pod of that
server, so a server upgraded from a release without the mount restarts its game
once.

## Configuration

Both binaries take their configuration from a YAML file, named by the only
command-line flag they have:

| Binary | Flag | Default path | Where the file comes from |
| --- | --- | --- | --- |
| manager | `--config` | `/etc/koujouo/manager.yaml` | the ConfigMap the deployment mounts |
| agent | `--config` | `/etc/koujouo/agent.yaml` | baked into the image |

[`examples/manager.yaml`](examples/manager.yaml) and
[`examples/agent.yaml`](examples/agent.yaml) list every key with its default
value. A key the file leaves out keeps its default; a file that is missing or
does not parse stops the binary with an error. The keys are lowerCamelCase, and
`log.development` and `log.level` choose the encoding (console or JSON) and the
level of the logs. Neither binary reads its configuration from environment
variables.

The manager's `controllerImage` is the image the agent Pods run: the controller
deploys it for the StatefulSets it creates and streams `/kojouo/agent` from its
own filesystem to the agents of another build, so it normally holds the
manager's own image. With an empty `controllerImage` the controller cannot
create a StatefulSet. The Helm chart always sets it to its own image, so the
`image` values of the chart are the single place to change it; the
`controllerImage` key of `examples/manager.yaml` is for `make run` only.

The agent's `tokenFile` names the file the controller's token Secret is mounted
as (`/var/run/koujouo/token` by default). Keep the default: the controller
mounts the Secret at that path, and the image configuration of the agent names
the same file.

### Image pull secrets

An image in a private registry needs a Secret on both Pods, and the chart covers
only one of them:

- `imagePullSecrets` of the chart, for the manager Deployment, which the chart
  passes to its Pod: `--set imagePullSecrets[0].name=<secret>`
- `.spec.agent.imagePullSecrets` of each `FactorioServer`, for its agent Pod:
  `imagePullSecrets: [{name: <secret>}]` under `spec.agent`

The chart cannot set the second: the agent Pods are created from the
`FactorioServer` spec, not from the chart. The Secret has to exist in the
namespace of the release (`koujouo-system` above) for the manager and in the
namespace of the `FactorioServer` for the agent; without it, the Pod of that
namespace stays in `ImagePullBackOff`.

`make run` runs the manager on the host with `examples/manager.yaml`.

## Known limitations

- If the game process exits on its own, for example after a crash, the agent
  exits as well and the kubelet restarts the agent Pod (`restartPolicy:
  Always`). The new agent restores the game from `agent-state.json` on the save
  volume, without waiting for a `configure` call from the controller. A game
  that keeps crashing ends in `CrashLoopBackOff`: look for the cause on the
  game's side (a mod, an out-of-memory kill) rather than at the operator.
  Toggling `.spec.suspend` is no longer needed to start the game again.
- The StatefulSet uses the `OnDelete` update strategy, so a controller image
  update does not replace the agent Pod: the manager streams the new agent
  binary into the running one and the game keeps running. Every other owned pod
  setting — `.spec.savePersistentVolumeClaimName`, `.spec.agent.resources`,
  `.spec.agent.imagePullSecrets` — reaches a running Pod only through a new
  Pod. The controller deletes the agent Pod when one of them changes, so **the
  game restarts once** while the new Pod starts and reuses the game binary on
  the save PersistentVolumeClaim. An image change alone does not restart it.
- The agent keeps the game binary of every version it ran on the save
  PersistentVolumeClaim (about 313 MB each). Size the claim with room for the
  versions you run on it.
- The Discord notification for a player who joins or leaves relies on the
  `[JOIN]` / `[LEAVE]` lines of the Factorio log. Its format was not verified
  against a live multiplayer session; only the parsing is unit tested.
- The RCON password reaches the game as a command line argument, so another
  process of the same Pod can read it from `/proc/<pid>/cmdline`. Factorio
  accepts it no other way. When you add a sidecar to the agent Pod, trust
  that process with the password.
- The agent RPC is plain text on TCP 9550, and the RPC token of a server
  travels in clear. The NetworkPolicy around the agent Pod therefore stays part
  of the defence: the controller admits the port from the manager namespace
  (`POD_NAMESPACE`) only. A CNI that does not enforce NetworkPolicy, or a
  manager that runs outside a cluster (`ManagerNamespace` unset, so no policy is
  created), leaves the port reachable from the whole Pod network — the token
  still has to match, but it can be read off the wire. Keep the manager and the
  agents on nodes and a network you trust. `status` is the one call without a
  token; it exposes the agent and game versions and the player count only.

### To Uninstall
**Delete the instances (CRs) from the cluster:**

```sh
kubectl delete -n <namespace> -f examples/factorioserver.yaml
```

Deleting a `FactorioServer` deletes its StatefulSet. The PersistentVolumeClaim
is yours and is not deleted.

**UnDeploy the controller from the cluster:**

```sh
helm uninstall koujouo -n koujouo-system
```

**Delete the API(CRD) from the cluster:**

The CRD carries the `helm.sh/resource-policy: keep` annotation, so
`helm uninstall` keeps it — together with the `FactorioServer`s it holds.
Delete it yourself once no FactorioServer is left (this deletes them all):

```sh
kubectl delete crd factorioservers.koujouo.anqou.net
```

## Project Distribution

### By providing a Helm Chart

The chart lives in [`charts/koujouo`](charts/koujouo) and is what the
[quick start](#to-deploy-on-the-cluster) installs. Every `v*` tag publishes it
to the Helm repository that GitHub Pages serves from the `gh-pages` branch:

```sh
helm repo add koujouo https://ushitora-anqou.github.io/koujouo
helm repo update
helm upgrade --install koujouo koujouo/koujouo -n koujouo-system --create-namespace \
  --version 0.1.0 --set image.tag=v0.1.0
```

`helm repo add` is needed once. `--version` picks the chart version, the tag
without its `v`, and `--set image.tag` the image of the same release. The
repository needs GitHub Pages enabled with `gh-pages` as its source (Settings
→ Pages → Deploy from a branch): the release workflow creates the branch on
the first `v*` tag, but the source branch is a repository setting.
[chart-releaser](https://github.com/helm/chart-releaser) uploads the archive
to the GitHub Release of the tag and writes the `index.yaml` the repository
serves; its configuration is [`.cr.yaml`](.cr.yaml).

The release carries the same archive, `koujouo-<version>.tgz`, with the chart
version and `appVersion` set to the tag without its `v` (`v0.1.0` gives
`koujouo-0.1.0.tgz`, chart version `0.1.0`, `appVersion: 0.1.0`). Install it
directly when you do not want the repository:

```sh
TAG=v0.1.0
VERSION=${TAG#v}
curl -LO "https://github.com/ushitora-anqou/koujouo/releases/download/${TAG}/koujouo-${VERSION}.tgz"
helm upgrade --install koujouo "koujouo-${VERSION}.tgz" -n koujouo-system --create-namespace \
  --set image.tag=${TAG}
```

The release keeps the `v` on the image tag (`ghcr.io/ushitora-anqou/koujouo:v0.1.0`)
while the chart carries the version without it. The chart defaults `image.tag`
to the image of its own release, the `v` plus its `appVersion`, so
`--set image.tag=${TAG}` only names that image explicitly; leaving the tag
empty runs the image built for the chart's release instead of `latest`, the
image of `master`. Override `image.repository` as well when you pull the
image from your own registry (see
[By pulling the published image](#by-pulling-the-published-image)).

To build the same archive from a checkout, package it yourself:

```sh
make release-chart VERSION=v0.1.0   # dist/koujouo-0.1.0.tgz
# or, without the Makefile:
helm package charts/koujouo
helm upgrade --install koujouo koujouo-0.1.0.tgz -n koujouo-system --create-namespace \
  --set image.repository=<some-registry>/koujouo --set image.tag=tag
```

`make release-chart` runs `helm lint` first and writes the archive into `dist/`
(ignored by git) with the version from `VERSION`, so `Chart.yaml` keeps its own
version. `make release` builds both artifacts of a release: the image pushed to
`IMG` (`make release-image`) and that chart archive.

`make manifests` refreshes the generated parts of the chart (the CRD and the
manager ClusterRole), so commit the chart together with the API changes it
reflects.

### By pulling the published image

The `Release image` workflow ([`.github/workflows/release.yml`](.github/workflows/release.yml))
builds the image with Nix and publishes it to GHCR, so you do not have to build
it yourself:

| What is pushed | Tags of the image |
| --- | --- |
| a commit on `master` | `master` and `latest` |
| a `v*` tag, for example `v0.1.0` | that tag only (`v0.1.0`), so an old tag never moves `latest` |

It is one multi-arch image (`linux/amd64` and `linux/arm64`), each architecture
built natively on its own runner. A `v*` tag also publishes the Helm chart of
that release to the Pages repository; see
[By providing a Helm Chart](#by-providing-a-helm-chart). Point the chart at the
image:

```sh
helm upgrade --install koujouo charts/koujouo -n koujouo-system --create-namespace \
  --set image.repository=ghcr.io/ushitora-anqou/koujouo --set image.tag=latest
```

## Contributing
Enter the development shell first; it provides every tool:

```sh
nix develop
```

| Command | What it does |
| --- | --- |
| `make all` | The gate CI runs: `fmt generate manifests lint-config lint test` (no e2e) |
| `make check-uncomitted` | Regenerates and fails if the tree is not clean afterwards |
| `make manifests generate` | Regenerates the CRD and the manager ClusterRole of the Helm chart and the DeepCopy code after editing `api/` |
| `make generate-capnp` | Regenerates `rpc/koujouo.capnp.go` after editing `rpc/koujouo.capnp` |
| `make lint` | Runs golangci-lint and `helm lint charts/koujouo` |
| `make lint-fix` | Runs golangci-lint and fixes what it can |
| `make secrets` | Scans the git history for committed secrets with gitleaks |
| `make test` | Scans the git history for secrets, then runs the unit and envtest tests |
| `make test-e2e` | End-to-end tests on a dedicated Kind cluster with the real Factorio binary |

Every push to `master` and every pull request runs the `CI` workflow
([`.github/workflows/ci.yml`](.github/workflows/ci.yml)) on both architectures the
image supports (`linux/amd64` and `linux/arm64`), which is `go mod tidy`,
`make all` and `make check-uncomitted`. `make all` regenerates the code and the
chart, lints them and runs the unit and envtest tests, so run it before you push.
`make test` begins with a gitleaks scan of the git history, so the workflow
checks out the full history (`fetch-depth: 0`). `make check-uncomitted` runs
`fmt generate manifests` once more and fails when that leaves anything
uncommitted — a generated file you forgot, an untracked file, or any other change
in your working tree.

The e2e tests have a workflow of their own
([`.github/workflows/e2e.yml`](.github/workflows/e2e.yml)): `make test-e2e` on
every pull request, on every push to `master`, nightly and on demand, on both
architectures (`linux/amd64` and `linux/arm64`, each on a native runner). The
Kind node image and the busybox/curl Pods are multi-arch, and the agent
downloads the headless Factorio build of its own architecture, so the same suite
runs on both. They post nothing to Discord unless `DISCORD_WEBHOOK_URL` is set;
the workflow passes the repository secret of that name when you configure one.
Run them only against a throwaway Kind cluster: they create and delete the
cluster `koujouo-test-e2e`.

The Nix flake only sees git-tracked files. Run `git add` on your changes
before `nix build .#manager` or `make docker-build`. The Go binaries are
built with [go2nix](https://github.com/numtide/go2nix) without a lockfile:
the module hashes come from `go.sum`, so a change of `go.mod`/`go.sum`
needs no hash update. Its Nix plugin needs Nix 2.34.9
(`nixVersions.nix_2_34`), which the dev shell provides as `nix`, so
`nix build .#manager` works there; outside of it pass `--option plugin-files`
as described in [AGENTS.md](AGENTS.md) (`make docker-build` supplies the
option and selects Nix 2.34.9 from the flake for you).

The design notes live in [docs/design.md](docs/design.md).

**NOTE:** Run `make help` for more information on all potential `make` targets

More information can be found via the [Kubebuilder Documentation](https://book.kubebuilder.io/introduction.html)

## License

Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.

