---
sidebar_position: 3
---

# The Connector CR

A `Connector` deploys one provider service and, when you ask it to, registers that service with a running platform. This page covers the whole life of a connector: the smallest custom resource that runs, the registration contract, how to hand it configuration and secrets without inlining either, and which condition to read when it does not come up.

## What a connector is

A connector is a provider service the platform calls out to — a compliance provider, a certificate authority integration, a timestamping service. It runs as its own workload with its own image, and the platform talks to it over HTTP.

The `Connector` custom resource (`otilm.com/v1alpha1`, short name `conn`) is how the operator deploys one. From a single object it renders a Deployment, a Service, a dedicated ServiceAccount, and a NetworkPolicy, plus a PodDisruptionBudget and a Prometheus ServiceMonitor when you ask for them. It then keeps all of that converged, exactly as it does for a `Platform`.

Registration is separate and optional. Deploying a connector makes it *reachable*; registering it makes the platform *aware* of it, so it appears in the administration UI and can be used. Omit `spec.registration` and the operator only deploys — useful when the platform registers the connector by some other route, or when you are bringing a workload up before a platform exists.

## A minimal Connector

`spec.image` and `spec.service` are the only two blocks the CRD requires. The probes, the health check and the environment below are optional. This sample sets them because its image serves health on a legacy path:

```yaml
apiVersion: otilm.com/v1alpha1
kind: Connector
metadata:
  name: x509-compliance-provider
  namespace: default
spec:
  image:
    repository: hub.omnitrustregistry.com/ilm/x509-compliance-provider
    tag: "1.3.1"
  service:
    port: 8080
  # x509-compliance-provider uses legacy /v1/health endpoint
  probes:
    liveness:
      path: /v1/health
      initialDelaySeconds: 15
      periodSeconds: 10
      failureThreshold: 3
    readiness:
      path: /v1/health
      initialDelaySeconds: 5
      periodSeconds: 10
      failureThreshold: 3
    startup:
      path: /v1/health
      periodSeconds: 10
      failureThreshold: 45
  # The v1 path alone spares each check a /v2/health request.
  healthCheck:
    path: /v1/health
  env:
    - name: SERVER_PORT
      value: "8080"
    - name: LOG_LEVEL
      value: "INFO"
```

`spec.image` requires both `repository` and `tag` — admission rejects the object without them — and an optional `digest` wins over the tag, pinning the image immutably. `spec.service.port` defaults to `8080` and `spec.service.type` to `ClusterIP`. `spec.replicas` defaults to `1`.

Apply it and watch the phase:

```bash
kubectl apply -f connector.yaml
kubectl get connectors -n default
# NAME                       PHASE     READY   HEALTHY   ENDPOINT                                                         AGE
# x509-compliance-provider   Running   1       True      http://x509-compliance-provider.default.svc.cluster.local:8080   …
```

## Registering with the platform

Add `spec.registration` and the operator posts the connector to the platform once it is `Running`:

```yaml
spec:
  registration:
    name: "X.509 Compliance Provider"
    platformUrl: "https://ilm.example.com/api"
    authType: none
    versions:
      - version: v1   # this connector serves only the v1 interface; the default is v2
```

`name`, `platformUrl`, and `authType` are all required. The operator supplies the connector's URL itself — the in-cluster Service address, `http://<name>.<namespace>.svc.cluster.local:<service.port>` — so the platform reaches the connector over the cluster network and you never write that address down. That holds when the connector runs in the platform's namespace: the connector's NetworkPolicy admits only its own namespace and the operator, so a platform in another namespace has to be admitted as described in [Network isolation](#network-isolation).

A version that is registered keeps its name in the platform, also when you rename or remove it in the spec. Give a version you add later a name that no connector in the platform uses.

Each version is registered once. The operator skips registration while the connector is any phase other than `Running` or a rollout is in progress, and skips a version on every later reconcile once its `uuid` is in the status, so a rolling update or a spec change never re-registers an already-known connector.

A failed registration is retried only when retrying can help. A 5xx, 408 or 429 response, a network error, or a success answer without a connector UUID is retryable, so the operator retries after 5 seconds and doubles the delay after each failure, up to 5 minutes. `nextAttemptAt` in the status shows when the next attempt is due; a spec change is tried at once. Any other 4xx response is a rejection: the request itself is wrong, the operator stops retrying, and `Degraded` stays `True` with reason `RegistrationFailed` until you fix the spec.

The condition, `message` in `status.registration.versions` and a `Warning` event show the HTTP status and, after it, the reason the platform gave, for example `registration failed with status 409: Object of type 'Connector' identified by My Connector already exists.` The operator cuts the reason to 512 characters. It shows the HTTP status alone when the answer has no readable reason, or when the reason repeats a value from `authAttributes`, which can be a credential. Look in the platform's logs then. A transport failure is reported as a generic phrase, because the request URL carries the platform's address.

### Versions

`versions` lists the connector interface versions to register: `v1`, `v2` or both. Leave it out for a connector that serves v2. ILM treats the two versions of a connector as two connectors and refuses a second connector with the same name, so with both versions at least one entry needs its own `name`; the other uses `registration.name`:

```yaml
spec:
  registration:
    name: "My Connector"
    platformUrl: "https://ilm.example.com/api"
    authType: none
    versions:
      - version: v2
      - version: v1
        name: "My Connector v1"
```

The versions share the URL, the authentication and the attributes. Each has its own result in `status.registration.versions`, and a rejected version does not hold up the other. Add a version later and the operator registers only that one. Remove a registered version and nothing happens in the platform: its result stays in the status, and you remove the connector there.

### The platformUrl contract

This is the field to get right, because a wrong value produces a 404 with no other clue.

:::warning[The /api prefix is part of platformUrl]
`spec.registration.platformUrl` is the platform's **base API URL, including its `/api` prefix** — for example `https://ilm.example.com/api`. Core serves its REST API under `/api` and the operator appends **only** the versioned endpoint (`/v2/connector/register`), so a `platformUrl` without the `/api` prefix produces a 404. A platform served under an additional path prefix carries that here too, for example `https://gateway.example.com/ilm/api`. A trailing slash is tolerated.
:::

```yaml
platformUrl: "https://ilm.example.com/api"     # correct — the /api prefix is present
platformUrl: "https://ilm.example.com"         # wrong — every registration 404s
```

The operator joins, and never rewrites: it does not inject a missing `/api`, and it does not strip a duplicated one. In-cluster addresses work as well as public ones — `http://core.<platform-namespace>.svc.cluster.local:8080/api` registers against Core directly, without a round trip through the edge. The operator renders Core under the clean Service name `core` on port 8080, so that address is the same in every namespace a platform runs in.

### Authentication

`authType` declares how the platform authenticates to the connector when it calls it. It is required, and it is one of five values:

| `authType` | Meaning |
|---|---|
| `none` | The platform calls the connector unauthenticated. |
| `basic` | HTTP basic authentication. |
| `certificate` | Mutual TLS with a client certificate. |
| `apiKey` | A shared API key. |
| `jwt` | A bearer JSON Web Token. |

Anything the chosen method needs — a key, a certificate, a credential pair — is carried in `authAttributes`, described next.

### Registration attributes

`authAttributes` and `customAttributes` are lists of attributes with a `name` and a `content`. The `content` is any JSON value; a list gives the attribute one value per element.

`authAttributes` carries what the auth type needs, for example `username` and `password` for `basic`. A password is an object with the key `secret` that holds the value.

`customAttributes` sets custom attributes of the connector in the platform. Define each one in the platform first and assign it to the **Connector** resource. Each value is sent with a content type, which must be the one in the definition. Leave `contentType` out and it follows from the JSON value: `string`, `integer`, `float`, `boolean` or `object`. Set it for any other type (`text`, `date`, `time`, `datetime`, `codeblock`, `file`), and for a whole number in a `float` attribute:

```yaml
customAttributes:
  - name: environment
    content: "production"
  - name: regions
    content: ["eu", "us"]
  - name: supportedUntil
    contentType: date
    content: "2027-12-31"
```

:::warning[ILM 2.21.0 and earlier refuse custom attributes at registration]
These versions refuse every registration with `customAttributes`. ILM 2.21.0 gives the reason `Not allowed to set custom attributes`. Register the connector without them and set them in the platform afterwards.
:::

:::warning[Attribute content is stored in the custom resource]
Both attribute lists live inline in the `Connector` object, so anyone who can read the object can read their values. Do not put a password, an API key, or a private key in an attribute. Deliver credentials to the connector process through `spec.secretRefs` instead, and let the connector read them from its own environment.
:::

## Delivering configuration and secrets

The connector's own configuration reaches it in four ways, none of which requires inlining a secret value in the custom resource:

| Field | What it does |
|---|---|
| `spec.env` | Non-sensitive environment variables, set directly on the container. The value is a `value`, or a `valueFrom` that reads it from the pod. |
| `spec.secretRefs` | Consume a `Secret` as environment (`type: env`) or mount it as a volume (`type: volume`), with per-key mapping. |
| `spec.configMapRefs` | The same, for a `ConfigMap`. |
| `spec.volumes` | Extra volumes mounted into the container by name and `mountPath`, each an `emptyDir` or an existing `PersistentVolumeClaim`. |

A reference names an object and chooses how it is consumed. With `type: env` a `keys` list maps an individual key to an environment-variable name; with `type: volume` the object is mounted whole at `mountPath`, and a `keys` entry can place a key at a specific `path` inside it:

```yaml
spec:
  secretRefs:
    - name: provider-credentials
      type: env
      keys:
        - { secretKey: apiToken, envVar: PROVIDER_API_TOKEN }
    - name: provider-tls
      type: volume
      mountPath: /etc/provider-tls
  configMapRefs:
    - name: provider-settings
      type: volume
      mountPath: /etc/provider
```

An `env` entry with `valueFrom` takes its value from a field of the pod (`fieldRef`), or from a resource limit or request of the connector's container (`resourceFieldRef`):

```yaml
spec:
  env:
    - name: POD_IP
      valueFrom:
        fieldRef:
          fieldPath: status.podIP
    - name: MEMORY_LIMIT_MIB
      valueFrom:
        resourceFieldRef:
          resource: limits.memory
          divisor: 1Mi
    - name: ADVERTISED_URL
      value: "http://$(POD_IP):8080"
```

The entries keep their order, so an entry can use the variables above it as `$(NAME)`. When a reference sets a variable with the same name as an `env` entry, the reference wins if it lists the variable in `keys`. The `env` entry wins over a reference without `keys`, which passes on every key of the object. `valueFrom` does not take `secretKeyRef` or `configMapKeyRef`: use `secretRefs` and `configMapRefs`, which also restart the connector when the value changes.

Values are projected by reference — through `secretKeyRef` or a volume mount — and never copied into the rendered Deployment.

Referenced objects are watched. The operator recomputes a checksum over every referenced `Secret` and `ConfigMap` on each reconcile and stamps it on the pod template, so editing a referenced object rolls the connector automatically; `status.configChecksum` is the value it last stamped. A reference that does not resolve is not a silent failure either: the connector goes `Failed`, `Degraded` becomes `True` with reason `MissingSecret` or `MissingConfigMap`, `Available` goes `False` with the same reason, and a `Warning` event names the object. The operator then requeues and self-heals as soon as the object appears — no restart, no reapply.

## Volumes that outlive the pod

A volume entry takes one source. An `emptyDir` is created fresh for each pod and lost with it, which suits scratch space and a cache. A `persistentVolumeClaim` names a claim you created in the same namespace, and its contents survive the pod:

```yaml
spec:
  volumes:
    - name: vendor-state
      mountPath: /var/lib/vendor
      persistentVolumeClaim:
        claimName: vendor-state
```

The claim is yours: you choose its size, its storage class and its access mode. For HSM appliance state shared by several connector replicas, use a `ReadWriteMany` claim; otherwise run one replica. Naming neither source leaves an `emptyDir`.

The operator mounts the volume into the connector container at `mountPath` and publishes it to the pod under `name`, which is how a `spec.sidecars` container mounts the same volume at a path of its own.

A claim holding key material an HSM client wrote — wrapped blobs, an enrolled client identity — is as sensitive as the `Secret` that seeded it, and deserves the same handling: restricted access to the namespace, and a backup story that accounts for what the volume contains.

## Additional ports

A connector that listens on more than its API port, for example for callbacks, names the other ports in `spec.additionalPorts`:

```yaml
spec:
  additionalPorts:
    - name: callback
      port: 9090
      ingressFrom:   # optional; opens this port only
        - ipBlock:
            cidr: 203.0.113.0/24
```

Each port is a TCP port with the same number on the container and on the Service. The connector's NetworkPolicy admits the same sources to it as to `service.port`. Registration, the health check, the probes and metrics keep using `service.port`.

`ingressFrom` on a port admits further sources to that port alone. Use it for a client that needs only that port: a source in `networkPolicy.ingressFrom` also reaches the connector's API, which has no authentication.

A port needs a name of at most 15 lowercase letters, digits and hyphens, with at least one letter. Names and numbers must be unique, and the name `http` and the number in `service.port` are taken. A connector takes up to 16 additional ports.

## Using an existing ServiceAccount

The operator creates a ServiceAccount for each connector, named after it. `serviceAccount.name` and `serviceAccount.annotations` change the name and add annotations, for example for a cloud workload identity. If a ServiceAccount with that name exists already, the operator takes it over: it changes its labels, and Kubernetes deletes it together with the connector.

To use a ServiceAccount that you or another tool manage, set `create: false`:

```yaml
spec:
  serviceAccount:
    create: false   # default true
    name: my-workload-identity
```

The pod then runs under that ServiceAccount, and the operator does not create, change or delete it. `name` is required, and `annotations` is refused because it would have no effect.

While the ServiceAccount does not exist, the connector is `Failed` with reason `MissingServiceAccount`, and a running Deployment stays as it is. The operator continues as soon as the ServiceAccount exists.

You can set `create: false` for a ServiceAccount the operator already created or took over. The operator then removes its owner reference once, so the ServiceAccount stays when you delete the connector. The labels and annotations it added stay too.

## Rolling out a change

A new image tag, an edited `Secret`, an edited `ConfigMap` — each of them rolls the pod. Under the apps/v1 default the old pod keeps serving until the new one reports Ready, so for the length of that handover two connector pods run at once.

That overlap is a hazard for a connector that is the sole writer of something outside the cluster. Two pods sharing one HSM token can each find a key missing and each create it, which leaves two keys under one identifier. Where the device limits how many clients may connect, the new pod cannot connect at all while the old one holds the slot, and the rollout stalls until someone breaks the cycle by hand. `spec.replicas: 1` does not avoid this: with a single replica the default bounds resolve to "start the new pod, keep the old one", which is the overlap itself.

`spec.strategy` is how a connector says it cannot overlap. `Recreate` terminates the old pod before the new one starts:

```yaml
spec:
  strategy:
    type: Recreate
```

A zero-surge rolling update narrows the overlap rather than removing it:

```yaml
spec:
  strategy:
    type: RollingUpdate
    rollingUpdate:
      maxSurge: 0
      maxUnavailable: 1
```

Kubernetes counts a pod as unavailable the moment it begins terminating, so it creates the replacement while the old pod is still shutting down and still holding whatever it holds. The overlap lasts as long as that shutdown. Zero surge suits a connector that wants a shorter window, or one that runs above a single replica; a sole writer needs `Recreate`.

Zero surge costs a gap in service, so Kubernetes requires `maxUnavailable` to be at least 1; the operator fills that in when you set `maxSurge: 0` and leave `maxUnavailable` out.

Without `spec.strategy`, the Deployment has the apps/v1 default, `RollingUpdate` with both bounds at 25% — the right choice for a connector that holds nothing exclusively. Removing the field returns a running Deployment to that default.

## Labels and annotations on every object

`spec.commonLabels` and `spec.commonAnnotations` go on every object the operator creates for a connector, and on its pods:

```yaml
spec:
  commonLabels:
    team: pki
  commonAnnotations:
    example.com/contact: pki-team
```

To set them for all connectors, use the operator's chart values `connectors.commonLabels` and `connectors.commonAnnotations`. With OLM, set the environment variables `CONNECTOR_COMMON_LABELS` and `CONNECTOR_COMMON_ANNOTATIONS` in the Subscription's `spec.config.env`, each a JSON object such as `{"team":"pki"}`. The operator does not start with an invalid label or annotation.

When a key is set in more than one place, the first of these wins: the operator's own labels and annotations; `podLabels`, `podAnnotations` and `serviceAccount.annotations`; the connector's common ones; the ones for all connectors. On the ServiceMonitor, `metrics.serviceMonitor.labels` wins over all of them. The selectors of the Deployment and the Service never change.

A change restarts the connector's pods, because it changes the pod template. A label or an annotation you remove from the configuration disappears from every object.

The operator lists the annotations it set on an object in the annotation `otilm.com/applied-annotations`, and removes only those. Annotations from other tools stay. If you configure an annotation that is already on an object, the operator overwrites its value and takes it over, so it is deleted when you remove it from the configuration. Do not edit `otilm.com/applied-annotations`.

Operator 1.2.0 and earlier did not keep this list. If you remove an entry from `serviceAccount.annotations` before the first start of a newer operator, or together with the upgrade, it stays on the ServiceAccount. Delete it by hand once.

## Giving every container a shared group

`spec.securityContext.fsGroup` adds one group to every container's supplementary groups. The kubelet also applies it as the group owner of mounted volumes, though only for volume types and CSI drivers that support ownership management. A sidecar whose contract names a fixed uid and gid needs it:

```yaml
spec:
  securityContext:
    fsGroup: 10001
```

There is no default, deliberately. On OpenShift the `restricted-v2` SCC allocates `fsGroup` from the namespace's own range and rejects a value outside it, so pinning one there needs a namespace range that admits the value or a custom SCC. Leave the field out and the pod carries no `fsGroup` at all, which is what most connectors want.

`runAsUser` and `runAsGroup` in the same block set the user and group the pod's containers run as, for an image that does not name a numeric user. A sidecar or init container that names its own keeps it. The OpenShift limit applies to `runAsUser` too. Root (`0`) is refused as a user.

`runAsNonRoot` in the same block is deprecated and has no effect. The pods always run as non-root, also when the value is `false`. Leave the field out.

## Probes

`spec.probes` replaces the default liveness, readiness and startup probe. Each takes `path`, `initialDelaySeconds`, `periodSeconds`, `failureThreshold` and `timeoutSeconds`. A probe you set replaces its default as a whole, so repeat the values you want to keep. Without `timeoutSeconds`, Kubernetes gives a probe one second to answer. A probe without a `path` is off, so `timeoutSeconds` needs one.

## Checking what the connector depends on

Readiness tells Kubernetes that the connector's process serves. Readiness leaves out what the connector depends on, such as an HSM, a database or a remote CA. An outage there must keep the pod in its Service. A `Running` connector can therefore still fail every operation.

The `Healthy` condition closes that gap. The operator asks a `Running` connector's own health endpoint on a period and records the answer:

- `True` when the connector reports itself up.
- `False` when it reports any other status.
- `Unknown` when the operator holds no report.

`kubectl get connectors` shows the condition as the `HEALTHY` column. The phase, `Available` and registration follow the Deployment alone.

The default check asks `/v2/health` and falls back to `/v1/health`. A connector on either interface therefore needs no configuration. A named path is checked alone:

```yaml
spec:
  healthCheck:
    path: /v1/health
    periodSeconds: 60
    timeoutSeconds: 5
```

`enabled: false` turns the check off and removes the condition.

:::note[NetworkPolicy]
The check is a request from the operator's pod to the connector's Service. The connector's own NetworkPolicy admits the operator; see [Network isolation](#network-isolation). With that policy turned off, a NetworkPolicy of yours that selects the connector must admit the operator. Otherwise `Healthy` stays `Unknown`, and each check holds one of the operator's reconcile workers until it times out.
:::

## Network isolation

A connector serves its API without authentication, so the operator renders a `networking.k8s.io/v1` NetworkPolicy for each `Connector`, named after it. The policy admits traffic to the connector's Service ports from two sources:

- pods in the connector's own namespace, so run a connector in its platform's namespace, where Core runs, or next to the proxy in front of it;
- the operator's pods, which [check the connector's health](#checking-what-the-connector-depends-on).

All other inbound traffic is dropped. Outbound traffic is not restricted.

The policy is on by default. Turn it off on a CNI that does not enforce NetworkPolicy, or when you manage the connector's isolation yourself:

```yaml
spec:
  networkPolicy:
    enabled: false   # default true
```

The operator only ever changes or deletes the policy it created. If a NetworkPolicy of yours already carries the connector's name, the operator leaves it as it is, renders none of its own, and reports a `NetworkPolicyNotOwned` warning event; rename or delete yours to let the operator manage the connector's policy.

Add further sources in `ingressFrom`. These need an entry:

- Prometheus scraping the connector's ServiceMonitor from another namespace;
- a platform or a proxy that runs in another namespace than the connector;
- clients outside the cluster, when `service.type` is `NodePort` or `LoadBalancer`.

For example, to let Prometheus in the `monitoring` namespace scrape the connector:

```yaml
spec:
  networkPolicy:
    ingressFrom:
      - namespaceSelector:
          matchLabels:
            kubernetes.io/metadata.name: monitoring
```

An entry is a Kubernetes `NetworkPolicyPeer`: an `ipBlock`, or a `namespaceSelector`, a `podSelector` or both. A `podSelector` alone selects pods in the connector's own namespace, which is admitted anyway. The entries open the connector's Service ports: `service.port` and every [additional port](#additional-ports). To open one additional port only, use the `ingressFrom` of that port.

Kubernetes checks some details, such as an `except` range outside its `cidr`, only when the operator writes the policy. The operator then creates no workload, but one that already runs keeps running with the policy it had, or with none if the policy was off. The operator's log shows the error.

:::note[How the operator recognizes itself]
The policy matches the operator by its namespace and by the `app.kubernetes.io/name: ilm-operator` label that every install channel puts on the operator's pod. The operator reads its namespace from its own pod when it starts. Run outside a cluster, it has none, and the policy admits only the connector's namespace. A Helm `nameOverride` changes that label, so the policy no longer admits the operator.
:::

## The shipped samples

Six ready-to-edit `Connector` samples ship with the operator:

| Sample | Shows |
|---|---|
| [`connector_minimal.yaml`](https://github.com/OmniTrustILM/operator/blob/main/config/samples/connector_minimal.yaml) | The smallest Connector that runs. |
| [`connector_full.yaml`](https://github.com/OmniTrustILM/operator/blob/main/config/samples/connector_full.yaml) | Every shipped Connector field with example values. |
| [`connector_with_registration.yaml`](https://github.com/OmniTrustILM/operator/blob/main/config/samples/connector_with_registration.yaml) | Self-registration of a v1 connector with the platform. |
| [`connector_otpki.yaml`](https://github.com/OmniTrustILM/operator/blob/main/config/samples/connector_otpki.yaml) | **OT PKI** connector — private-registry image, pull secret, and its secret-backed login password key. |
| [`connector_timestamp_formatting.yaml`](https://github.com/OmniTrustILM/operator/blob/main/config/samples/connector_timestamp_formatting.yaml) | **Timestamp formatting** connector — private-registry image and pull secret. |
| [`connector_network_discovery.yaml`](https://github.com/OmniTrustILM/operator/blob/main/config/samples/connector_network_discovery.yaml) | **Network discovery** provider on several replicas — old-pods-first rollout, a 30 s grace period, a PodDisruptionBudget, a writable `/tmp`, and the database URL and credentials from a Secret. |

The full index, including every `Platform` and `Proxy` sample, is in [`config/samples/README.md`](https://github.com/OmniTrustILM/operator/blob/main/config/samples/README.md).

## Observing a Connector

```bash
kubectl get connectors -n <namespace>
kubectl describe connector <name> -n <namespace>   # phase, conditions, registration
kubectl get events -n <namespace> --sort-by=.lastTimestamp | tail
```

The printed columns are the phase, the ready replica count, the `Healthy` condition, the in-cluster endpoint, and the age. `status` additionally records `currentImage` (the image actually resolved), `configChecksum`, `observedGeneration`, and `registration`.

### Phase

`status.phase` is a single-word summary of where the connector is:

| Phase | Meaning |
|---|---|
| `Pending` | Declared by the API for completeness. The reconciler never writes it — a `Connector` goes straight to `Deploying` on first sight. |
| `Deploying` | The operator is reconciling, or the Deployment has no ready replicas yet. |
| `Running` | Every desired replica is ready. The health check and the registration, when configured, run from here. |
| `Updating` | Some but not all replicas are ready — a rollout is in flight. |
| `ScaledDown` | `spec.replicas` is `0`. This is a settled state, not a fault. |
| `Failed` | The Deployment reports a replica failure, or a referenced `Secret`, `ConfigMap` or `ServiceAccount` is missing. |

A connector in any phase other than `Running` or `ScaledDown` is requeued every 30 seconds, so a transient problem clears on its own.

### Conditions

The operator sets the condition types below. Each carries a `reason` you can match on, and the reasons below are the complete vocabulary:

| Condition | Reason | Status | What it means |
|---|---|---|---|
| `Progressing` | `Reconciling` | `True` | The connector's resources are being reconciled — first sight, or the spec changed. |
| `Progressing` | `WaitingForReplicas` | `True` | No replica is ready yet; the pods are still starting. |
| `Progressing` | `RolloutInProgress` | `True` | Some replicas are ready and some are not. |
| `Progressing` | `DeploymentComplete` | `False` | The rollout finished; nothing is in flight. |
| `Progressing` | `ScaledToZero` | `False` | `spec.replicas` is `0`; nothing is in flight. |
| `Available` | `AllReplicasReady` | `True` | Every desired replica is ready. |
| `Available` | `ReplicaFailure` | `False` | The Deployment cannot bring pods up. |
| `Available` | `ScaledToZero` | `False` | `spec.replicas` is `0`; the connector is deliberately paused. |
| `Available` | `MissingSecret` / `MissingConfigMap` / `MissingServiceAccount` | `False` | A referenced object does not exist. |
| `Degraded` | `Running` | `False` | Every replica is ready and nothing has failed. This is the condition you want to see. |
| `Degraded` | `ScaledToZero` | `False` | `spec.replicas` is `0`; nothing has failed. |
| `Degraded` | `ReplicaFailure` | `True` | The Deployment's pods are failing — read the pod events and logs. |
| `Degraded` | `RegistrationFailed` | `True` | The platform rejected the registration, or it could not be reached. The message carries the HTTP status only — the reason lives in the platform's own logs. |
| `Degraded` | `MissingSecret` / `MissingConfigMap` / `MissingServiceAccount` | `True` | A referenced object does not exist. The message names it. |
| `Healthy` | `Up` | `True` | The connector reports itself up. |
| `Healthy` | `Degraded` / `Down` / `OutOfService` / `Unknown` | `False` | The reason names the status the connector reports. |
| `Healthy` | `NotRunning` | `Unknown` | The operator asks only a `Running` connector. The reason stays until the first check after the start ends. |
| `Healthy` | `NoAnswer` | `Unknown` | The connector gave no complete answer. |
| `Healthy` | `NoHealthReport` | `Unknown` | The connector answered without a health report, as from a missing endpoint. The message carries the HTTP status. |

`Degraded=False` with reason `Running` is the resting state — a `Degraded` condition is always present once the connector has been up, so read its `status`, not its presence.

Registration records its outcome separately, in `status.registration`:

```yaml
status:
  registration:
    uuid: 3f0b…                 # the first version of the spec
    status: waitingForApproval
    registeredAt: "2026-08-17T09:14:22Z"
    versions:
      - version: v2
        name: My Connector
        uuid: 3f0b…                 # the identifier the platform assigned
        platformUrl: https://ilm.example.com/api
        status: waitingForApproval  # or connected, failed, offline
        registeredAt: "2026-08-17T09:14:22Z"
        observedGeneration: 1
      - version: v1
        name: My Connector v1
        status: failed
        message: registration failed with status 409
        observedGeneration: 1
```

`versions` holds one result per version; the fields above it repeat the first version of the spec. A `uuid` means the platform accepted the version. `status` is then the platform's own view of it at that moment, and it is one of `waitingForApproval`, `connected`, `failed`, or `offline`. `failed` without a `uuid` is a 4xx rejection the operator recorded for that generation. Only a spec change retries it (annotations don't bump the generation). A `message` without a `status` is a failure the operator retries. The block records the outcome of registration rather than the connector's live health. Live health is what the conditions are for.

## Removing a Connector

```bash
kubectl delete connector <name> -n <namespace>
```

The operator adds the `otilm.com/finalizer` finalizer before it does any work, so deletion is orderly rather than abrupt: the finalizer holds the object while the operator finishes its work and emits a deletion event. The Deployment, Service, ServiceAccount, NetworkPolicy, PodDisruptionBudget, and ServiceMonitor all carry owner references to the `Connector`, so Kubernetes garbage-collects them once the object is gone.

By default the operator does not call the platform, so a registered connector stays in the platform's inventory and its name stays taken. Remove it there yourself, or let the operator do it as described in [Removing it from the platform too](#removing-it-from-the-platform-too).

Secrets and ConfigMaps the connector referenced are yours, not the operator's — they were only read, never owned, so they survive the deletion. So does a ServiceAccount used with `serviceAccount.create: false`.

### Removing it from the platform too

Set `removeOnDelete` to remove the connector from the platform when you delete the `Connector`:

```yaml
spec:
  registration:
    platformUrl: "https://ilm.example.com/api"
    name: "My Connector"
    authType: none
    removeOnDelete: true
```

The operator then removes every version that has a `uuid` in `status.registration`, and nothing else. It asks the platform the version was registered with, which it records as `platformUrl` in the same place, even if you changed `spec.registration.platformUrl` later. If that address redirects, for example from `http` to `https`, the operator records the address it was redirected to.

Operator 1.2.0 and earlier did not record the platform, so a connector they registered stays in the platform when you delete it. Remove it there yourself once.

| Answer of the platform | What the operator does |
|---|---|
| Removed, or not known to the platform | The deletion continues. |
| Refused, for example because the connector is in use or the operator has no permission | The deletion continues and the connector stays in the platform. |
| Not reachable, or a server error | The operator tries again every 10 seconds. About two minutes after the deletion it stops, and the connector stays in the platform. |

When a connector stays, a `PlatformRemovalFailed` event and the operator's log name its UUID and the reason. Remove it in the platform yourself. The operator never forces the removal of a connector that is in use.

#### Allowing the operator to remove connectors

Removing a connector needs a login. The operator logs in with a token of its own Kubernetes ServiceAccount, which it requests for each attempt. The token is valid for 10 minutes and is not stored. Set the platform up once for each cluster:

1. Read the cluster's token issuer and its public keys:

   ```bash
   kubectl get --raw /.well-known/openid-configuration      # the value of "issuer"
   kubectl get --raw /openid/v1/jwks | base64 | tr -d '\n'   # the keys, Base64-encoded
   ```

2. In the authentication settings of the platform, add an OAuth2 provider with these values:

   | Setting | Value |
   |---|---|
   | Issuer URL | The issuer |
   | JWK Set | The Base64-encoded keys |
   | Username claim | `sub` |
   | Audiences | The `platformUrl`, written exactly as in `status.registration` of the `Connector` |

   Leave the client ID and the login URLs empty, so that nobody can sign in through this provider.

3. Add a role that has only the permission to delete connectors.
4. Add a user named `system:serviceaccount:<operator namespace>:<operator ServiceAccount>` and give it that role. For the Helm chart and OLM, `kubectl get serviceaccount -n <operator namespace>` shows the name.

:::warning[Always set the audience]
Without an audience the platform accepts a token the cluster issued for any other receiver.
:::

Things to know:

- When the cluster changes its signing key, copy the keys again. If the platform can reach the cluster's key URL, set it as the JWK Set URL instead.
- The platform accepts one provider for each issuer. Many clusters use the issuer `https://kubernetes.default.svc.cluster.local`, and two of them cannot use the same platform this way. Give one its own issuer with the API server option `--service-account-issuer`.
- The cluster must sign its tokens with RS256, which is the usual setting.
- Use an `https` address for a platform outside the cluster, because the token travels with the request.
- Whoever can write the status of a `Connector` can choose which connector the operator removes. Do not give that permission to users.

## Where to look next

- [The Platform CR](./platform.md) — the platform the connector registers with, and how its edge and API are exposed.
- [Installation](../installation.md) — installing the operator and its upstream prerequisites; a first platform is stood up in [Run your first platform](./platform.md#run-your-first-platform).
- [Troubleshooting](../troubleshooting.md) — reading a resource that is not converging.
- [Connector samples](https://github.com/OmniTrustILM/operator/tree/main/config/samples) — the variants above, ready to edit.
- [Deployment using the Kubernetes Operator](../overview.md) — the rest of the operator's documentation.
