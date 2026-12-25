# Disaster recovery test

`kind-failover.sh` runs the warm-standby failover of [docs/disaster-recovery.md](../../docs/disaster-recovery.md) on a local kind cluster, with fakes only (no cloud, nothing to pay for). It is not run by CI.

```sh
tests/dr/kind-failover.sh            # builds Dockerfile.rootless from the checkout
IMAGE=gitdepo:dev tests/dr/kind-failover.sh   # or use an image that is already built
KEEP=1 tests/dr/kind-failover.sh     # keep the cluster (kind delete cluster --name gitdepo-dr)
```

It needs docker (running), kind, kubectl and helm. Without one of them it prints `SKIPPED (not a pass)` and exits 2. It exits 0 only when every check passed, and 1 on the first failure, after dumping the pods and logs.

Setup: one kind node and three namespaces.

- `region-a`: PostgreSQL (the primary) and the chart, one instance.
- `region-b`: a streaming replica made with `pg_basebackup -R -C -S region_b`, and the chart with `standby.enabled=true`.
- `dr-client`: a client pod outside both regions.

Each region's volume is a directory of the node. One `cp -a` of region A's directory to region B's stands in for share replication: repositories, LFS and attachments are on that volume.

It checks that:

1. the standby's database is in recovery and its Deployment runs 0 replicas;
2. after the copy, a pushed branch and a new issue reach the replica's database (but not the copied git data);
3. after region A is deleted and the replica promoted, region B starts in read-only maintenance mode, both issues and the attachment uploaded before the copy are there, a write answers 503, and the clone passes `git fsck` and has no `late` branch;
4. `contrib/dr/missing-refs.sh` reports exactly the branch pushed after the copy (exit 1);
5. with writes open, pushing that branch again from the client's clone clears the report, a new issue can be created, the clone has both branches, and `gitea admin audit verify` passes on the promoted database.

Not covered: Redis (the test runs one instance without `ha.enabled`, so its queues are on the volume), object storage outside the volume, search pods and a failback.
