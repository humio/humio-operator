# HumioNode: per-node pod lifecycle

**Status:** preview, behind `spec.featureFlags.enableHumioNodeCRs` (default `false`)

This document explains the `HumioNode` CRD and its reconciler. Several rules look arbitrary. If you simplify them, you
can double a node pool, empty one, or start a reconcile storm.

| File | Holds |
|---|---|
| `api/v1alpha1/humionode_types.go` | the CRD types |
| `internal/controller/humionode_controller.go` | the per-node reconciler |
| `internal/controller/humiocluster_humionodes.go` | HumioCluster's create and delete of CRs, and its requests to replace a pod |
| `internal/controller/humiocluster_emptypool.go` | emptying a pool configured with zero nodes |
| `internal/controller/node_pod_construction.go` | pod construction shared by both reconcilers |

## 1. What changes when the flag is on

Without the flag, `HumioClusterReconciler` creates and owns the pods. With the flag, it creates one `HumioNode` per
node, and `HumioNodeReconciler` creates and owns that node's pod.

```
flag off:   HumioCluster ──owns──> Pod
flag on:    HumioCluster ──owns──> HumioNode ──owns──> Pod
```

The branch sits at the start of `ensurePodsExist`, not around `createPod`. The flag applies to every pool.

**Install the `HumioNode` CRD before you start the operator, even with the flag off.** The HumioCluster reconciler lists
and watches `HumioNode` objects whatever the flag says. Without the CRD, the operator does not start. `helm upgrade`
does not apply the chart's `crds/` directory, so apply `config/crd/` server-side.

### 1.1 Turning the flag off

The flag decides only whether new nodes get a CR. A CR that exists keeps managing its node. It replaces its pod (§14),
repairs a dead pod (§14.1), and runs its eviction strategy on removal (§13). So `HumioCluster` counts such a CR as a
node whatever the flag says:

- **Creation.** The legacy path counts `legacy pods + live CRs` (§2). It never builds a pod on a claim that a CR
  remembers. A legacy scale-up during a CR's first build can still pick the same free claim. The second pod then stays
  `Pending`.
- **Removal.** Surplus CRs go as in §8. `processDownscaling` stays out of a pool that holds any CR (§8.2). When the CRs
  are gone, it removes the legacy pods. It needs `enableDownscalingFeature` and LogScale 1.173.0 or newer.

**Turning the flag off is not a rollback.** A pod that a CR owns stays with that CR. To return a pool to the legacy
path, remove its CRs one at a time.

## 2. Node counting: `legacy pods + HumioNode CRs`

`countPoolNodes` (`humiocluster_humionodes.go`) answers "how many nodes does this pool have". A legacy pod has no
`humio.com/humionode` label, and `HumioClusterReconciler` owns it. Creation and deletion must use this same total.

| Rule | Failure |
|---|---|
| Count CRs only | A live pool reads as 0 nodes when the flag turns on. The pool **doubles**. |
| Count every pod and every CR | A node counts twice: as its CR and as its pod. A scale-down **collapses** the pool. |

Legacy pods plus CRs counts each node once in every state. Nothing adopts existing pods. Legacy pods leave through the
normal rolling update.

`humio.com/humionode` is the discriminator. `createPod` sets it only when the owner is a `*HumioNode`. A pool-wide
`ListPods` returns both kinds, so filter.

### 2.1 Terminating CRs are excluded; terminating pods are not

A deleted `HumioNode` stays in `List` results until the `core.humio.com/node-lifecycle` finalizer (§13.1) is released.
Under `Drain` this has no time limit. If you count such a CR as live, the surplus stays above zero, and the deletion
path walks the whole pool. So `countPoolNodes` skips CRs with a `DeletionTimestamp`.

Pods are not filtered. The legacy path counts terminating pods, and the legacy half of the total must agree.
`liveHumioNodes` holds this rule, and every count must call it. A count that includes terminating CRs lets
`waitForNewHumioNodes` finish before the new CR is in the cache. The next reconcile then creates a second replacement.

## 3. Pod identity: label plus owner UID

`findOwnedPod` selects pods with the label `humio.com/humionode: <CR name>`. It then checks that `ownerReferences[].UID`
matches the CR UID. **You need both.** Kubernetes can reuse a name, but never a UID. A `HumioNode` deleted and created
again under the same name can match the old pod that is still terminating. The reconciler then reports a dying pod and
never creates a new one.

The pod name is not known before `createPod` generates it. `status.podName` loses the pod if a crash falls between
`Create` and the status write. `createPod` sets the label **after** `ConstructPod` returns. `ConstructPod` computes the
pod hash, and a later label cannot restart existing pods.

## 4. CR naming and the 63-character budget

A CR name is `<full pool name>-<6 random chars>`, like a pod name. It has no ordinal, because a free-slot search races
with itself. A node's identity is the UID of its CR. `createPod` copies the CR name into a pod label, and a label value
has a limit of 63 characters. The operator checks the length at creation. Without the check, the API server rejects the
pod and the `HumioNode` requeues every 5 seconds. A pool name has 56 characters to use. A longer name works for pods
that HumioCluster owns, but not for a `HumioNode`.

## 5. `spec.nodePoolName` holds the FULL pool name

`HumioNodeSpec.NodePoolName` holds `(*HumioNodePool).GetNodePoolName()`. This is the cluster name for the default pool,
and `<cluster>-<pool>` for a named pool. The pod label `humio.com/node-pool` has the same value. `resolveNodePool`
matches this exact string. A raw suffix or an empty string matches nothing, and the node stays in `Provisioning` with no
error. Code that creates CRs must set `hnp.GetNodePoolName()`.

`spec.clusterName` and `spec.nodePoolName` cannot change after creation; a CEL rule on each field refuses the update. A
node that moved to another cluster or pool would keep the old pod and disk. To move a node, delete the HumioNode.

## 6. Cache visibility after a create

Both reconcilers wait until a new object appears in the cached client. `waitForOwnedPod` waits for a pod, and
`waitForNewHumioNodes` waits for CRs. Without the wait, a fast requeue sees the old state and creates a duplicate.
Random name suffixes mean nothing else stops it. `waitForPodTimeoutSeconds` (10) limits the waits. They block.

## 7. PVC selection stays serialized

`HumioNodeReconciler` picks its own PVC through `newPodAttachments` and `FindNextAvailablePvc`. These find claims in use
from the observed pods. That is safe only because reconciles run one at a time. **Do not raise `MaxConcurrentReconciles`
above 1 without first moving PVC selection to HumioCluster.** Two concurrent reconciles would claim the same PVC.

The reconciler passes the claims that the other HumioNodes of the pool remember as `pvcClaimNamesInUse`
(`claimsRememberedByOtherNodes`). A node that replaces its pod leaves its claim unmounted, so the claim looks free. A
node that took it would boot on another node's disk and identity.

**A rebuilt pod mounts the same claim, and no other.** The first pod of a node takes a free claim, and the reconciler
writes its name to `status.volumeClaimName`. When the node rebuilds its pod (§14), `requireRememberedClaim` accepts that
claim only. LogScale keeps a node's identity in a file on its disk, so a pod on its own disk is the same LogScale node.
If a pod takes another claim and its owner comes back, two pods mount one disk and corrupt its data. LogScale does not
catch this, because both pods read the same file. So the node waits and logs a warning while any pod of the pool mounts
the remembered claim. A terminating pod counts. The same holds while the claim is being deleted.

**A claim is forgotten only when it is gone for good.** When the cache does not list the claim, the node asks the API
server directly. If the API server has it, the cache is behind, and the node waits. If not, the disk is gone. The node
takes a free claim and writes a `VolumeClaimLost` Event. It returns as a new LogScale node with no data.

## 8. Scale-down, and the two loops that do it

The removal loop in `Reconcile` is **not** filtered by `NodePoolFilterHasNode`. That filter tests `GetNodeCount() > 0`,
so it excludes a pool scaled to zero, and that pool would stay full.

| Function | Gate | Deletes |
|---|---|---|
| `ensureSurplusHumioNodesDeleted` | none; it does nothing for a pool with no live CR | surplus `HumioNode` CRs |
| `ensureEmptyNodePoolHasNoPods` | `enableDownscalingFeature` off; it waits while the pool holds any CR | legacy pods of a pool whose spec sets `nodeCount: 0` |

CR deletion follows the CRs, not the flag (§1.1). Pod deletion for an empty pool repairs a fault of the legacy path
(§9), so it has no flag gate.

**`removalTarget` never uses the `GetNodeCount()` fallback.** That function falls back from the spec to the status
count, to autoscaling, then to zero, so a pool with no `nodeCount` would read zero. The loop removes CRs down to the
spec `nodeCount`, zero included. For an autoscaled pool, it removes down to the autoscaler count in status. For any
other pool, it removes none and logs why.

Both functions delete **one object per reconcile**, newest first. The newest node has had the least time to receive
data. The code sorts explicitly, because `List` orders by name, which is random. One object per reconcile does not keep
two drains apart alone (§13.2). `ensureSurplusHumioNodesDeleted` passes over a CR that holds a replacement request
(§14). If every CR of the pool is replacing, the surplus waits. Surplus beyond the number of CRs is legacy pods, which
this path must not delete. Neither function calls `Delete` again on an object with a `deletionTimestamp`. Each repeat
call asks for a requeue, and the reconcile never settles.

### 8.1 No `HumioCluster` status writes from this loop

**Nothing in this loop may write `HumioCluster` status.** A status write restarts the feedback loop in §9. So the loop
never calls `updateStatus`, even on error. `ensureEmptyNodePoolHasNoPods` takes no `*HumioCluster` parameter, so the
compiler enforces this. `nodePoolAllowsMaintenanceOperations` does not gate the loop, because a gate would make
scale-down depend on other pools.

### 8.2 Only one part of the operator removes nodes from a pool

With `enableDownscalingFeature` on, `processDownscaling` would also remove nodes from the same pool. The CR path leaves
out a terminating CR, and the legacy path counts every pod. Together they remove too many nodes. So `processDownscaling`
asks `poolIsCRManaged` and stops for any pool that holds a HumioNode CR. **A terminating CR counts here**, unlike in
`countPoolNodes`. A removal in progress is when the two paths disagree.

The guard stops the decision, not the function. The legacy path still unregisters the nodes it listed and unmarks a pod
it had marked. A mixed pool scales down CRs first. When no CR is left, the guard opens.

**A pool removed from the spec empties the same way.** `HumioCluster` finds such a pool from its pods and CRs. It
empties the pool through a temporary pool that asks for zero nodes. In that pool the surplus loop does not pass over a CR
with a replacement request, because that CR could never build its new pod. The pool's other resources go after the last
CR and pod. A rename is a remove plus an add, so a typo in a pool name drains that pool.

**Any new code that removes pods from a pool must ask the same guard.** `handleUnmarkedEvictions` and
`unmarkPodsForEviction` skip a pod that a HumioNode owns, through `podIsOwnedByHumioNode`. Without the skip, the legacy
repair reads a drain as drift and clears the mark. LogScale then stops moving the node's data, and the drain waits for a
handoff that never happens.

## 9. The empty-pool reconcile storm

A pool with zero nodes can start a loop on the legacy path. The loop strips and adds the pool status entry on every
reconcile, uses a full CPU core, and deletes the pool's pods. `hasNoUnusedNodePoolStatus` and
`ensureEmptyNodePoolHasNoPods` prevent it.

**The mechanism.** Stripping the `status.nodePoolStatus` entry is not neutral. With no entry,
`NewHumioNodeManagerFromHumioCluster` defaults the pool revision to `0` and the hash to `""`. Revision `0` means "first
time for this pool", which adds the entry again at revision 1. Revision 1 does not match the live pods.
`PodComparison.processAnnotations` rates any revision difference `Critical`, and the pods are deleted.

**Two rules keep the loop shut. Neither works alone.**

- `hasNoUnusedNodePoolStatus` tests whether the pool is **configured** (`NodePoolFilterIsConfigured`), not its node
  count. A pool in `hc.Spec.NodePools` keeps its entry at any count. The default pool is configured when the spec sets
  `nodeCount` or `autoscaling`. Entries of removed pools still go.
- `ensureEmptyNodePoolHasNoPods` deletes the pods of an empty pool. With `enableDownscalingFeature` on, it does nothing,
  and `processDownscaling` empties the pool with a LogScale eviction per node.

If you restore a node-count test in the first rule, the loop returns. If you remove the second function, the pods of an
empty pool stay. A "no storm" test can pass on the first rule alone, so test both in one paired assertion.
`enableHumioNodeCRs` gates neither rule. `ensureEmptyNodePoolHasNoPods` skips a pod that a `HumioNode` owns, because the
HumioNode reconciler builds a deleted pod again.

### 9.1 Why `ensureEmptyNodePoolHasNoPods` is scoped to exactly zero

The function reads the spec field, not `GetNodeCount()`. Only `nodeCount: 0` empties a pool. At a higher count, a
scale-down must go through `processDownscaling`, which waits for the data handoff. The function makes no eviction call.
The last node of an empty pool can hold data that exists nowhere else. Then `canBeSafelyUnregistered` never becomes true,
and scale-to-zero hangs.

## 10. Phases, and the fields that are not populated

| Phase | Meaning |
|---|---|
| `Provisioning` | the node is not serving as a joined node: it has no pod, no pool or cluster matches it, its pod has not met the join strategy, or a joined pod's containers are not ready |
| `Active` | the node has joined under its pool's join strategy, and its pod's containers are ready (§15) |
| `Removing` | the node is being deleted and its eviction strategy is running |
| `Unregistering` | under `Drain` only: LogScale reported the node safe to remove, and the pod is being deleted (§13.3) |
| `Replacing` | the node is deleting and rebuilding its own pod (§14). For `kubectl` only: nothing gates on it |

`Provisioning` has several causes, so `kubectl get humionodes` also shows a `Joined` column. It shows the reason of the
`Joined` condition (§15):

| `Joined` | Meaning |
|---|---|
| (empty) | the node has never had a pod |
| `Joined` | the current pod has met its join strategy. With `Provisioning`, its containers are not ready now |
| `Joining` | the current pod is within its normal start time, or the pod has gone and the next one is not built yet |
| `NotJoining` | the pod has not joined after its startup threshold; an Event names the cause (§15.6) |
| `GateNotWritable` | the pod met its strategy, but the operator may not patch `pods/status`, so it stays out of traffic (§15.3) |

`status.nodeID` is the LogScale node number of the current pod, asked from the pod itself (§13.3). A new pod sets it back
to `0`. `status.joinedAt` is written the first time the node is `Active`, and never again. `status.conditions` holds
`Joined` (§15) and `NodeIdentified` (§13.3).

`status.observedGeneration` is declared and never assigned, so it always reads `0`. **Do not gate on it.**

## 11. Shared pod construction

`node_pod_construction.go` holds the pod construction code of both reconcilers. `createPod` takes the pod `owner`: the
`HumioCluster` or the `HumioNode`.

## 12. Limits of the current implementation

- **No pod-delete admission webhook.** Nothing intercepts a pod deletion, so `kubectl drain` and `kubectl delete pod`
  are not coordinated with LogScale. Only the removals and replacements that the operator starts run a strategy.
  A webhook added here has these constraints:
  - Scope `Operations` to what the handler decides: `Delete` on `pods`, `Create` on `pods/eviction`. `OperationAll`
    also matches pod create. With `FailurePolicy: Fail`, pod creation then depends on the webhook.
  - Do not put a label selector on the `pods/eviction` rule. An `Eviction` object has no labels, so it drops every
    eviction. Use a namespace selector.
  - An eviction request carries no pod. Fetch the pod by name.
  - A `pods` delete rule cannot stop an eviction. It runs after the containers have stopped, and a refusal leaves the pod
    object behind. Allow a pod that already has a `deletionTimestamp`.
  - The operator's own deletions pass through admission. `deleteOwnedPod` ends every drain and replacement with a plain
    `Delete`. Decide from the HumioNode's state (terminating, or a replacement request for this pod), not from who asks.
- **`status.nodeCount` counts pods.** The per-pool HumioNode counts are in `status.nodePoolStatus` (§15.5).
- **Two join strategies only.** `PodReady` and `Timeout` exist. Nothing waits for a node to fill its disk or to hold its
  segments.
- **Service selectors are not eviction-aware.** A pod being removed stays in service endpoints.

## 13. Eviction strategies

`evictionStrategy` on a node pool decides how a node of that pool leaves. The operator copies the resolved value onto
each `HumioNode` at creation, and nothing reconciles it afterwards. A removal under way finishes under its original
rules and survives an operator restart. **Editing the pool's value does not reach a node that exists.** To end a slow
removal, annotate that `HumioNode` with `humio.com/force-finalize`.

| Value | Behaviour |
|---|---|
| `Immediate` | Delete the pod at once. No delay, and no notice to LogScale |
| `DrainTimeout` | Wait `drainTimeoutSeconds`, then delete the pod whatever the node has finished. When the owning HumioCluster is being deleted, delete the pod at once |
| `Drain` | Ask LogScale to move the node's data away, wait until it reports the node safe to remove, delete the pod, then unregister the node (§13.3) |

**The pool field defaults to `Drain`. The `HumioNode` field, and the code's fallback for an empty or unknown value, are
`Immediate`.** The operator always writes the HumioNode field, so the default reaches only a hand-made or older
HumioNode. Such a node must not inherit a wait with no time limit. `Drain` can wait for ever. `DrainTimeout` always
ends, but it only delays: the pod keeps serving and LogScale is told nothing.

### 13.1 The lifecycle finalizer

`core.humio.com/node-lifecycle` gives a removal time to run. It differs from the generic `core.humio.com/finalizer`, so
you can tell them apart in `kubectl get humionode -o yaml`.

- **`Reconcile` tests `DeletionTimestamp` first.** That routes a terminating CR to the deletion branch.
- **The wait requeues. It never sleeps.** With one worker, a blocking wait on a stuck pod stops every other `HumioNode`.
  `waitForOwnedPod` and `waitForNewHumioNodes` do block, so do not copy their pattern.
- **`status.drainStartedAt` is set once and never reset.** A restart then resumes the wait.
- **The reconciler deletes its own pod** and does not rely on the owner-reference cascade. It deletes the CR with
  `Background` propagation, because under `Foreground` the garbage collector deletes the pod right after the owner.

**Both escapes work:** the global `--enable-finalizers=false` switch and the `humio.com/force-finalize` annotation.
Either skips the strategy and releases the finalizer at once. A CR created with the annotation never gets a finalizer.
So the annotation ends a stuck removal, and is not a per-node opt-out.

### 13.2 One node leaves a pool at a time

`ensureSurplusHumioNodesDeleted` starts no removal while any CR of that pool is terminating. It also waits while a pod of
the pool remains and its HumioNode has gone: `Immediate`, and switched-off finalizers, release the CR before the pod
stops. With finalizers off, the pod has no deletion mark until the garbage collector reaches it. A pod whose CR still exists does not count, so a pod stuck in `Terminating` stops no scale-down. Scale-downs
are therefore sequential. At the 300-second default, ten nodes to five takes about 25 minutes.

**The wait stops that pool only.** While it waits, the function returns an empty result. The loop then goes on to the
other pools and the rest of the reconcile, such as upgrades, the license and the cluster state. A `Requeue` would skip
all of these for every pool until the removal ends. No requeue is needed: `HumioCluster` watches its CRs, and the
terminating CR going away wakes it. A pod whose CR has gone sends HumioCluster no event, so that wait ends on the next
periodic reconcile.

**No limit applies across pools.** Under `Drain` this is safe. LogScale places no data on a node marked for eviction and
counts only unmarked copies, so two drains at once lose nothing. Under `Immediate` or `DrainTimeout` nothing is handed
off. One change that scales down two such pools can take two nodes away at once. With replication factor 2, a segment
can then lose both local copies, and only bucket storage holds it. A replacement in one pool can also run while a
removal runs in another.

**A removal holds back replacements in the same pool** (§14). Each takes a node out of service. Granting a replacement
during a removal would put two nodes of the pool out at once.

**An empty pool removes its CRs before its legacy pods.** `ensureEmptyNodePoolHasNoPods` deletes no pod while the pool
holds any CR. A CR may be draining, and a legacy pod deleted there gets no drain.

### 13.3 How `Drain` runs

`reconcileDrain` runs on every reconcile of a terminating HumioNode whose strategy is `Drain`. Each pass does the first
step that applies:

1. **The owning HumioCluster is being deleted, or is gone.** Delete the pod and release the finalizer, with no LogScale
   call. Moving data protects nothing when every node leaves.
2. **The pod is gone and the phase is `Unregistering`.** The handoff finished. Unregister the node, then release the
   finalizer.
3. **The pod is gone and the phase is `Removing`.** Somebody else removed the pod before the handoff finished. Release
   the finalizer and **do not unregister**: the node may hold the only copy of a segment. The eviction mark stays, which
   keeps the dead node out of placement. A warning names the node, because somebody must unregister it by hand.
4. **The pod is terminating and the phase is `Unregistering`.** Wait. Otherwise each status update starts another pass
   that asks LogScale again.
5. **The node number is unknown.** Wait, or skip the drain for a pod that never answered (below).
6. **Otherwise the drain runs.** Set `status.drainStartedAt` once. Ask LogScale whether the node is marked for eviction,
   and send the mark while the answer is no. Do not read this from `drainStartedAt`: it is stored before the mark is
   sent. Then ask every 15 seconds whether the node can be safely unregistered. When it can, write `Unregistering`
   **before** you delete the pod.

The pod keeps running, and stays in the Service endpoints, for the whole wait. `Unregistering` exists because, after a
restart, "pod gone, handoff finished" looks like "pod gone, handoff not finished". The stored phase tells them apart.
`unregisterNode` treats a node that LogScale no longer lists as success, and checks the node list again after the call.

**The node number.** LogScale's eviction calls take a node number. The HumioNode asks its own pod. Every LogScale HTTP
response carries `Server: Humio-<version> (<number>, <role>)`, including `/api/v1/is-node-up`, which needs no login. The
operator calls `<pod>.<cluster>-headless.<namespace>:8080` (`https` with the cluster CA when TLS is on). It stores the
answer in `status.nodeID`. Never match the pod name against LogScale's node list: it shows `EXTERNAL_URL`, which a user
may set to any form. **Allow the operator to reach each LogScale pod on port 8080.** If a NetworkPolicy blocks it, a
removal waits.

| `NodeIdentified` reason | Meaning | At removal |
|---|---|---|
| `Learned` | the number is known | drain with it |
| `Unreachable` | the pod answered its readiness probe, but the operator cannot reach it. One `NodeNotReachable` Event names the pod | wait |
| `NotAnswered` | the pod never answered anyone | skip the drain, if the guards below allow it |

The operator asks the pod only after it has answered somebody: its containers are or have been ready, or its startup
probe on port 8080 has passed. LogScale opens its HTTP port only after the node has registered, so a pod that answered
may hold data. With a readiness probe that is not an HTTP or TCP check on port 8080, a running humio container counts as
answered. The operator asks an unreachable pod once a minute, because a failed call can take 3 seconds and there is one
worker.

**The drain is skipped only for a pod that never answered.** The HumioNode must also hold no replacement request and
must never have had a joined node (`status.joinedAt` is unset and the phase is not `Active`). The operator then deletes
the pod and releases the finalizer, with no mark and no unregister. A warning names the node. This assumes that a pod
that never answered holds no data. The guards cover a new pod on an old disk: a replacement, and a rebuilt pod of a node
that had joined. Otherwise the drain waits, and its log line names `humio.com/force-finalize`. Without the skip, a new
node that never starts could never be removed, and neither could any later scale-down of the pool.

**A `Drain` has no time limit.** A node that holds data that exists nowhere else never reports itself safe to remove. It
then stops every later removal and replacement in its pool (§13.2). `humio.com/force-finalize` releases the finalizer and
sends no unregister, so LogScale keeps an entry for the node until somebody unregisters it by hand. A pool that needs a
guaranteed end asks for `DrainTimeout`.

## 14. Replacing a node's pod

A pod must sometimes be replaced while its node stays: its settings no longer match the pool, or it is older than
`expireAfter`. For a pod that a HumioNode owns, **HumioCluster deletes nothing.** It writes `humio.com/replace-pod: <pod
name>` on the owning HumioNode, and that HumioNode replaces its own pod. Legacy pods are still deleted directly.

**The ownership filter sits in the deletion loop, and nowhere earlier.** `ensureMismatchedPodsAreDeleted` and the
`expireAfter` pass still compare every pod and skip only the delete. If you filter these pods out of the pod list, a
pool of HumioNode pods shows no difference. It never enters `Upgrading`, its wanted revision never advances, every node
stays on the old version, and the operator reports success.

**At most `maxUnavailable` nodes of a pool are replaced at a time.** This is the pool's own
`updateStrategy.maxUnavailable`, the same number the old path uses. It is 1 unless the pool sets it.

- **The annotation is the only record the limit reads.** `grantPodReplacement` asks nothing while that many other CRs of
  the pool carry it. Do not read the `Replacing` phase instead. HumioCluster writes the annotation before that phase
  exists, so a phase check starts one replacement too many.
- **A terminating CR stops all requests in the pool**, whatever the limit (§13.2).
- **The CR being asked never counts against the limit.** A CR that already carries a request may always have it
  overwritten. That is how a corrected setting reaches a stuck node. The limit can fall below the number out, for
  example when `maxUnavailable` is lowered. A rule that only left the CR out of the count would refuse the correction.
- **One pass keeps the names it has asked.** The pool listing cannot yet show a request that the same pass wrote. The
  pass counts its own names with the listing. A pass looks at the first `maxUnavailable` out-of-date pods, sorted by
  name. A pass on a stale copy asks the same CRs again, and the API server refuses a stale write as a conflict.

**The limit is stricter than the old path.** The old path deletes up to `maxUnavailable` pods in each pass. With
`ReplaceAllOnUpdate`, the default, it does not wait for the new pods to be ready. The HumioNode path counts the nodes
that are out. A place frees only when the new pod has joined and is `Ready`. So a HumioNode pool is replaced
`maxUnavailable` nodes at a time, each waiting until its new pod is `Ready`.

**What the limit does not cover.** The old path shares these gaps:

- **A pod that is down for another reason does not count.** Examples are a crashed pod being rebuilt (§14.1), a pod
  still joining after a scale-up, and a pod on a lost machine. A rolling update waits for ready pods and covers them.
  With `ReplaceAllOnUpdate` the replacements come on top.
- **Zones.** With `enableZoneAwareness`, the requests of one pass fall in one zone. A second settings change during a
  rollout, or a change during `expireAfter` cycling, can move the pool to another zone early. With `maxUnavailable`
  above 1, nodes in two zones can be out together. With zone awareness off, any zones can be out together.
- **Pod names under TLS.** A new pod takes the name of the first free node certificate. With two pods out, two
  HumioNodes can swap names. Each keeps its own claim, so each stays the same LogScale node. For a short time, LogScale's
  address for one node points at the other's pod, and queries sent there fail.
- **Turning TLS on or off.** This changes `EXTERNAL_URL` between `http` and `https`, so every pod is replaced. While old
  and new pods run together, an old pod without TLS cannot check a new pod's certificate. Queries between them fail
  until the last old pod is replaced. No data is at risk. A larger `maxUnavailable` shortens that window.

**An evicted pod of a HumioNode ends the pass.** An evicted pod, like any pod with errors, switches off the zone filter
and the wait for ready pods. The old path deletes its evicted pod and ends the pass. For a HumioNode pod, the pass asks
for nothing and returns an empty result, so the other pools go on. Going on would let one pass ask nodes in several
zones. The pool's replacements wait until the HumioNode has deleted that pod (§14.1):

- an evicted pod: at once;
- a `Pending` pod whose claim is on a machine that no longer exists: once the claim is being deleted. HumioCluster
  deletes such a claim later in the same pass, so this takes a few passes;
- a `Pending` pod whose claim does not exist: never. The replacements wait until somebody deletes the pod by hand. This
  pod never started, so it holds no data. It needs a fault from outside, such as a claim with its protection removed.

**The operator refuses a request, and leaves the pod running on its old settings, when:**

| Case | Why |
|---|---|
| The HumioNode is being removed | Removal wins. Two paths would delete one pod |
| The pod named is not the pod this HumioNode owns | Deleting it would remove a pod with no coordination |
| The pool is gone from `spec.nodePools`, or the HumioCluster is being deleted | The HumioNode could not build the pod again (§8.2) |
| `NODE_ROLES` changed and the pod keeps a disk | LogScale refuses to start a node whose role changed on a surviving disk. A `NodeRoleChangeRefused` Event says what to do. The refusal lifts when the two values match. A role read from a Secret or a ConfigMap (`valueFrom` or `environmentVariablesSource`) cannot be compared: the operator logs a warning and replaces the pod |

`HumioCluster` checks the role when it writes the request, and the HumioNode checks again before it deletes the pod.
**A role change after that delete is not caught**, and neither is a role change on a pod that fails (§14.1). The new pod
runs the new role on the old disk, and LogScale refuses to start it. Restore the old role, then delete the failing pod
by hand.

**The request names the pod by name in `humio.com/replace-pod` and by UID in `humio.com/replace-pod-uid`.** HumioCluster
writes both in one update. The HumioNode decides by the UID. With TLS, a new pod takes the name of the first free node
certificate, which after a deletion is the deleted pod's own name. If you decide by name, the HumioNode takes its new pod
for the old one and deletes it for ever. For a request with no UID, the HumioNode reads the UID just before the first
delete. Under TLS that costs one more restart of the new pod.

**What the HumioNode does with a request.** It stores the claim its pod mounts, writes `Replacing`, deletes the pod with
the requested UID, and waits. When the pod has gone, it builds a new one on the same claim (§7). It removes both keys of
the request, in one update, only when the new pod has joined and is `Ready` (§15). With the readiness gate, a pod
joins a few seconds before it is `Ready`, because the kubelet waits for the join condition. A replacement that never
becomes `Ready` keeps the request and holds one of the pool's places.

**A replacement does not stop a removal.** A scale-down passes over the replacing HumioNode and removes another (§8). For
a while, one node more than the limit can be out of service. A replacement that never starts must not also stop every
scale-down of the pool. The other order is held back: no replacement starts while a removal runs (§13.2). A
`ReplacementWillNotStart` Event names the pods. To end a replacement that will never finish, correct the setting, or
remove the annotation by hand. HumioCluster overwrites a request whose pod name or UID has changed. So a corrected
setting reaches the stuck node, even when the new pod has the old name.

**A replacement tells LogScale nothing.** A pod that keeps its disk returns as the same LogScale node, so no data moves.
A graceful shutdown already asks the cluster to treat the node as alive for a few minutes
(`SetConsideredAliveUntilOnGracefulShutdown`, a LogScale preview feature). An eviction mark would switch that off. The
HumioNode logs a warning if LogScale shows no such request. The operator never switches the feature on.

### 14.1 A pod that can never serve again

A HumioNode builds a pod only when it finds none. A pod that can never run again would hold the node in `Provisioning`
for ever. HumioCluster's clean-up loop skips such a pod. So the HumioNode deletes it (`podCannotServeAgain`), and the
next pass builds a new one. There are two cases, and only two:

| Case | Cause | The new pod |
|---|---|---|
| The pod is in phase `Failed` or `Succeeded` | Usually the kubelet evicted it under pressure. The object stays | Mounts the same claim, and returns as the same LogScale node with its data |
| The pod is `Pending` and its claim is being deleted | The claim's disk was on a machine that no longer exists, and HumioCluster deletes such claims under the `OnNodeDelete` claim policy. The claim cannot go while this pod refers to it | Waits until the claim has gone, then takes a fresh claim (§7) |

A `Running` pod whose claim is being deleted is left alone. It still serves.

This repair does not wait behind the `maxUnavailable` limit. That limit stops healthy pods being taken down together. A
dead pod is already out of service.

**The repair does not check `NODE_ROLES`.** A pool whose role changed and whose pod then fails gets a new pod with the
new role on the old disk, and LogScale refuses to start it. Restore the old role, then delete the failing pod by hand.

## 15. Joining: join strategies and batches

A new node downloads data before it answers queries fast. So a new node must not count as ready, and must get no client
traffic, until it has **joined**. Only a few new nodes of a pool join at one time. All of this reaches only pods that a
HumioNode owns. Legacy pods behave as before.

### 15.1 The settings

Three fields on each pool, beside the eviction fields:

| Field | Default | Meaning |
|---|---|---|
| `joinStrategy` | `PodReady` | when a new node counts as joined |
| `joinTimeoutSeconds` | none | required with `Timeout` |
| `joinBatchSize` | `2` | the largest number of new nodes of the pool that join at one time |

A named pool does not take the top-level values, as for the eviction fields. A pool that sets none gets the defaults.
The HumioNode reads these fields from its pool on every pass and copies nothing. A change reaches every node that has
not joined yet. A node that has joined stays joined.

### 15.2 The strategies

| Strategy | The node joins when |
|---|---|
| `PodReady` | the pod's `ContainersReady` condition is true |
| `Timeout` | `ContainersReady` has stayed true for `joinTimeoutSeconds` without a break |

The countdown starts at the last change of `ContainersReady`. A readiness drop starts it again, and an operator restart
resumes it. The decision reads `ContainersReady`, never `Ready`, because the gate in §15.3 makes `Ready` wait for this
decision. `Timeout` makes no call to LogScale. With the default probe, "ready" means only that the HTTP server answers
`/api/v1/is-node-up`.

**A strategy applies only until the pod has joined once.** After that, the node is `Active` whenever its containers are
ready. Without this rule, a short readiness drop would remove a long-serving node from `Active` for the whole timeout.
The `Joined` condition records the join. A new pod sets it back to false.

With TLS, a new pod can carry the name of the pod it follows. So the HumioNode forgets a pod that has gone, and stores
that, before it builds the next one. A reused name then never carries over a join or a node number.

A replacement ends only when the new pod has joined and is `Ready` (§14). Under `Timeout`, the next node waits until the
last one has had its time. `updateStrategy.minReadySeconds` also spaces replacements, and the two waits add up.

### 15.3 The readiness gate

A pod that a HumioNode builds carries the readiness gate `humio.com/joined`. Kubernetes counts the pod `Ready`, and puts
it in the client Services, only when the HumioNode sets that pod condition to true. It does this when the node joins. The
headless Services publish pods that are not ready, so LogScale nodes still reach a joining pod. The gate is added after
the pod hash is computed, so it starts no rollout.

The pod condition is written first, and the `Joined` condition second. A HumioNode therefore never reads as joined while
its pod is out of traffic. The operator never writes the pod condition false.

**The gate needs `patch` on `pods/status`.** Before it builds each pod, the HumioNode asks the API server whether the
operator has the permission. If not, it builds the pod with no gate, and the pod gets traffic when its containers are
ready. A `JoinGateDisabled` Event names the pod. The join strategy then only paces scale-ups and upgrades. If the
permission goes after a gated pod was built, that pod stays out of traffic when it joins. Its `Joined` reason is
`GateNotWritable`, and one `JoinGateNotWritable` Event names it. It joins by itself when the permission returns.

Know these effects:

- **A downgrade during a join leaves that pod out of traffic.** An older operator does not set the gate's condition.
  Delete a pod that is stuck this way, and it is rebuilt.
- **`HumioCluster` waits for the gate.** `nodePoolPodsReady` reads `Ready`, so a pool returns to `Running` only when
  every node has joined. The steps after that wait wait too, such as the license, the version in status and the clean-up
  of removed pools. On a new cluster, create it with `PodReady`, then set `Timeout`. The change needs no restart.
- **A PodDisruptionBudget counts a joining pod as unhealthy.** With `unhealthyPodEvictionPolicy: AlwaysAllow`, a drain
  may evict a joining pod at any time.
- **An autoscaled pool reads fewer ready pods while a batch joins.** The autoscaler may wait before it scales further.
  A scale-down takes the newest node, which may be one that is joining.

### 15.4 Batches

`ensureHumioNodesExist` creates no HumioNode while any live HumioNode of the pool is still joining. When none is, it
creates `min(joinBatchSize, shortfall)`. A HumioNode is joining when its phase is not `Active`, or when it holds a
replacement request. HumioCluster writes the request while the node still reads `Active`. A terminating HumioNode and
the legacy pods never hold the pool.

Replacements follow `maxUnavailable`, not `joinBatchSize` (§14). A replacement takes a working node out of service, and
`joinBatchSize` does not raise that limit.

### 15.5 What the status shows

Each `status.nodePoolStatus` entry holds four counts of the pool's HumioNodes. Each HumioNode is in one count. The first
matching rule wins:

| Count | The HumioNode |
|---|---|
| `humioNodesRemoving` | is terminating |
| `humioNodesReplacing` | holds a replacement request, whatever its phase |
| `humioNodesJoined` | is `Active` |
| `humioNodesJoining` | anything else |

Legacy pods are in none of them, and `status.nodeCount` still counts pods. **The status write fills entries that exist.
It never adds or removes one**, for the reason in §9. A pool removed from the spec loses its entry, so its emptying shows
in no count. `status.orphanedNodePools` names it.

### 15.6 A node that does not join

**A node that never joins stops its pool's scale-up.** A fault in the settings, such as a bad image, hits every node
alike. Stopping after one batch leaves two broken pods, not thirty. A fault on one machine stops the scale-up too, until
somebody acts.

When a node has not joined after its start threshold, its `Joined` reason becomes `NotJoining`. The operator writes one
Warning Event `NodeNotJoining` on the HumioNode and one on its HumioCluster. The text names the pod and its error, such
as `CrashLoopBackOff` or `Unschedulable`. The threshold is the pod's startup probe,
`initialDelaySeconds + failureThreshold × periodSeconds`, plus `joinTimeoutSeconds` under `Timeout`. It is 10 minutes for
the default probe and when there is no probe. It is a hint, not a deadline.

To end it, fix the cause, or lower `nodeCount`. The newest HumioNode goes first. Its pod never answered, so its removal
needs no drain (§13.3). A replacement or a rebuilt pod that never starts does need one. Remove it with
`humio.com/force-finalize`.
