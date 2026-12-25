# Disaster recovery test

`kind-failover.sh` runs the warm-standby failover of [docs/disaster-recovery.md](../../docs/disaster-recovery.md) on a local kind cluster, with fakes only (no cloud, nothing to pay for). It is not run by CI.

```sh
tests/dr/kind-failover.sh            # builds Dockerfile.rootless from the checkout
IMAGE=gitdepo:dev tests/dr/kind-failover.sh   # or use an image that is already built
KEEP=1 tests/dr/kind-failover.sh     # keep the cluster and its kubeconfig (it prints how to use and delete them)
CLUSTER=other tests/dr/kind-failover.sh   # another cluster name
```

It needs docker (running), kind, kubectl and helm. Only without one of them does it print `SKIPPED (not a pass)` and exit 2. It exits 0 only when every check passed, and 1 on any failure, after dumping the pods and logs, also when the failing command itself exited 2. It refuses to start when a kind cluster of that name exists already (so it never deletes a cluster it didn't create), and deletes only its own at the end unless `KEEP=1`. The cluster gets a kubeconfig file of its own and every `kubectl` and `helm` call uses it, so your kubeconfig is neither read nor changed, and switching its context during the run can't send a delete to another cluster.

`tests/dr/kind-failover_test.sh` tests the script itself with stub `docker`, `kind`, `kubectl` and `helm` (no docker needed): a whole run, a command that exits 2 (exit 1, not "skipped"), an existing cluster (refused, nothing deleted), a failed create (nothing deleted), and that every `kubectl` and `helm` call uses the run's own kubeconfig.

`contrib/dr/missing-refs_test.sh` tests `missing-refs.sh` alone, without a cluster or a database: refs on disk, a missing commit and repository, a repository in a project on the legacy layout, and the incomplete answers it must refuse with exit 2 (a failed psql, no input, the trailer dropped, a row dropped, a row after the trailer, malformed rows).

Setup: one kind node and three namespaces.

- `region-a`: PostgreSQL (the primary) and the chart, one instance.
- `region-b`: a streaming replica made with `pg_basebackup -R -C -S region_b`, and the chart with `standby.enabled=true`.
- `dr-client`: a client pod outside both regions.

Each region's volume is a directory of the node. One `cp -a` of region A's directory to region B's stands in for share replication: repositories, LFS and attachments are on that volume. As the runbook says for one instance without `ha.enabled`, the copied LevelDB queues and bleve indexes are then deleted.

It checks that:

1. the standby's database is in recovery and its Deployment runs 0 replicas;
2. after the copy, a pushed branch and a new issue reach the replica's database (but not the copied git data);
3. after region A is deleted and the replica promoted, region B starts in read-only maintenance mode, both issues and the attachment uploaded before the copy are there, a write answers 503, and the clone passes `git fsck` and has no `late` branch;
4. `contrib/dr/missing-refs.sh` reports exactly the branch pushed after the copy (exit 1; a failed query stops the test, and exit 2 is a failure);
5. with writes open, pushing that branch again from the client's clone clears the report, a new issue can be created, the clone has both branches, and `gitea admin audit verify --anchor` passes on the promoted database with the audit chain head the replica had at promotion.

Not covered: Redis (the test runs one instance without `ha.enabled`, so its queues are on the volume), Git pods and Azure Files, object storage outside the volume, search pods and a failback.

kind may not run inside a nested container (a cloud development container, for example); there the script stops at the docker check with exit 2. Check changes there with `bash -n` and `shellcheck`, and run it on a machine with docker.
