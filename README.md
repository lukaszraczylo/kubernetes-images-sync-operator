# kubernetes-images-sync-operator

Kubernetes operator backing up images into the local / S3 compatible storage.

## Description

Operator was created to simplify the impex between open-to-world and air-gapped environment.
As transfer of the deployment manifests is relatively easy, images are a completely different story.
Air-gapped environments usually have issues with missing images and amount of data required to be transferred between them.
This operator takes care of it and ensures that no images were missed out ( including initImages and ephemeralImages ) and 
each export does not copy the same image twice. Each export writes its own complete copy of the images it matches.

## Getting Started

Operator installation


```
helm repo add raczylo https://lukaszraczylo.github.io/helm-charts/
helm install kube-images-sync raczylo/kube-images-sync
```

## Starting the backup

Please remember that backups are triggered whenever the new object appears

```yaml
apiVersion: raczylo.com/v1
kind: ClusterImageExport
metadata:
  name: backup-20240901
spec:
  name: backup-20240901
  jobAnnotations:
    my-fancy-export: 11-09-2024
  # Excludes will remove all images with listed wording in the name (not the tag or digest) from the backup list
  # excludes:
  #   - nginx

  # Includes will add ONLY images with listed wording in the name to the backup list
  includes:
    - busybox

  # Works only with images within specified namespaces
  # namespaces:
  #  - default
  #  - longhorn

  # Works with all images EXCEPT of the ones within namespaces specified
  # excludedNamespaces:
  #  - my-awesome-namespace

  additionalImages:
    - minio/minio:RELEASE.2024-09-09T16-59-28Z

  basePath: /images # base path in the target directory
  storage:
    target: S3 # or FILE, see "FILE storage"
    s3:
      bucket: my-backup-in-s3
      region: us-west-2
      accessKey: yyy
      secretKey: zzz
      # Endpoint allows you to direct the backup to your own S3 compatible endpoint like minio
      # endpoint: http://127.0.0.1:8010
      # secretName: my-secret-in-cluster # Instead of accessKey / secretKey, see "S3 credentials"
      # useRole: true # Current role to be used instead of access / secret keys
      # roleARN: my-awesome-role # Instead of picking the default role, use the specified one
  maxConcurrentJobs: 1
```

## FILE storage

Jobs have no volume by default. Name a PersistentVolumeClaim in the namespace of the `ClusterImageExport`:

```yaml
  basePath: /images
  storage:
    target: FILE
    file:
      claimName: image-backups
```

The backup and cleanup Jobs mount the claim and set `fsGroup: 1001`, so the worker can write to it. The archives are at `<basePath>/<export name>/` in the claim. A claim with access mode `ReadWriteOnce` works only if all Jobs run on one node, so use `ReadWriteMany` or `maxConcurrentJobs: 1`. The claim must exist, or the Job pods stay `Pending`. Keep it until the cleanup Jobs of its exports finish.

Without `claimName`, the archives go to the filesystem of the Job pod and are lost with it, unless your cluster adds a volume to the Jobs (for example with an admission webhook). The export then shows this in `status.warning`.

## S3 credentials

Use one of these:

* `secretName`: a Secret in the namespace of the `ClusterImageExport` with the keys `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`. This keeps the keys out of the custom resource.
* `accessKey` and `secretKey`: the operator copies them into a Secret for each Job. The Secret is deleted with the Job. The keys do not appear in Job or Pod specs, and the operator does not copy an annotation that holds a key to a Job. If a quota or policy refuses the Secret, the Job does not start and the operator retries.
* `useRole: true`, with an optional `roleARN` (a full ARN, or a role name in the current account).

## Images that are exported

The operator reads Deployments, DaemonSets, StatefulSets, Jobs, CronJobs, and `Running` or `Succeeded` pods that have no controller (static pods included). It does not read pods of other controllers, for example custom operators. It skips an image reference that does not parse and reports it in `status.warning`. An export that matches no image ends as `FAILED`, and TTL and retention ignore it.

## Jobs in other namespaces

Backup and cleanup Jobs run in the namespace of the `ClusterImageExport`. A Job uses the ServiceAccount with the name of the operator ServiceAccount if that namespace has one. If not, it uses `default`. To give Jobs an IAM role there, create a ServiceAccount with the operator's name and add the role annotation.

## Changing the destination

A change of `storage.target`, `storage.file.claimName`, `basePath`, S3 `bucket`, `region` or `endpoint` exports the images again to the new destination. An image with a running job changes after the job ends.

The operator does not delete the old copies at the time of the change. It lists the old destinations in `status.previousLocations` and removes them when you delete the `ClusterImageExport`.

* The cleanup uses the credentials in the current `spec.storage.s3`. They must have delete access to old buckets too, or the cleanup Job fails.
* The operator keeps a directory if another `ClusterImageExport` uses the same, a parent or a child directory, now or before. This also applies to the current destination. You must delete such data by hand.

## Automatic Cleanup (TTL & Retention)

To prevent old exports from accumulating, you can configure automatic cleanup using TTL (time-based) or retention policies (count-based).

> **WARNING**: When a ClusterImageExport is deleted, the actual backed up images in storage are also deleted. Make sure your retention settings align with your backup requirements. The export object goes away when the cleanup Job is created, so check the Job if the data must be gone.

### TTL-based cleanup

Delete exports after a specified number of days:

```yaml
apiVersion: raczylo.com/v1
kind: ClusterImageExport
metadata:
  name: daily-backup-2024-12-18
spec:
  name: daily-backup
  basePath: /backups/daily
  storage:
    target: S3
    s3:
      bucket: my-backup-bucket
      region: eu-west-1
      useRole: true
  maxConcurrentJobs: 5
  # Delete this backup 30 days after completion
  ttlDaysAfterFinished: 30
```

### Retention-based cleanup

Keep only the last N successful/failed exports of one backup set. A set is all exports in a namespace with the same `basePath`, storage target, S3 bucket and claim. An export without a `retention` block is also part of the set. A `retention` block without `maxSuccessful` means 3, and without `maxFailed` means 1. An export that completed once (`status.succeeded`) counts as successful, even if a later image fails. Retention does not count or delete an export that it cannot expire (see [Upgrade notes](#upgrade-notes)).

```yaml
apiVersion: raczylo.com/v1
kind: ClusterImageExport
metadata:
  name: weekly-backup-2024-w51
spec:
  name: weekly-backup
  basePath: /backups/weekly
  storage:
    target: S3
    s3:
      bucket: my-backup-bucket
      region: eu-west-1
      useRole: true
  maxConcurrentJobs: 5
  # Keep the last 12 successful backups (3 months of weekly backups)
  # Keep only the last 2 failed backups for debugging
  retention:
    maxSuccessful: 12
    maxFailed: 2
```

### Combined TTL + Retention

You can use both policies together. The export will be deleted when either condition is met:

```yaml
apiVersion: raczylo.com/v1
kind: ClusterImageExport
metadata:
  name: monthly-backup-2024-12
spec:
  name: monthly-backup
  basePath: /backups/monthly
  storage:
    target: S3
    s3:
      bucket: my-backup-bucket
      region: eu-west-1
      useRole: true
  maxConcurrentJobs: 10
  # Keep backups for up to 1 year
  ttlDaysAfterFinished: 365
  # But also limit to last 12 monthly backups
  retention:
    maxSuccessful: 12
    maxFailed: 1
```

## Upgrade notes

Read these before you upgrade from a release that does not have this section.

```
helm repo update
helm upgrade kube-images-sync raczylo/kube-images-sync
```

* **TTL and retention apply only to new exports.** This also stops them for exports of an earlier release that used them, for example with a kustomize install. To opt one export in, add the annotation `raczylo.com/auto-cleanup: "true"`. TTL counts from `status.completedAt`. An export without that time gets it when it next completes.
* **Stop the old operator first.** Scale its Deployment to 0, then upgrade. Without this, the old pod can apply TTL or retention in the moment when the new CRDs exist and the old pod still runs.
* **The operator does not clean up a destination that only a `ClusterImage` names.** If you changed `basePath` or the storage target on an earlier release, delete the old copies by hand. The operator logs each one. An older export also keeps its finished images where they are. Only a change that you make after the upgrade exports images again.
* **Images that another export depends on stay in storage.** Earlier releases marked an image `PRESENT` if any export had it, so only one export holds the archive. The operator sets `status.keepImages` on that export. TTL and retention do not delete it. If you delete it by hand, its images stay in storage.
* **The default worker image changes.** Earlier charts set `workerImage` to `0.5.54`. The default is now the worker of the chart release. A `workerImage` that you set yourself stays. `helm upgrade --reuse-values` keeps the old worker and operator tags, so add `--set controllerManager.manager.env.workerImage="" --set controllerManager.manager.image.tag=""`.
* **`helm uninstall` keeps the CRDs.** Your `ClusterImageExport` and `ClusterImage` objects stay. To remove them, delete the objects before you uninstall, because their finalizer needs the running operator. Then delete the CRDs by hand.
* **An S3 `basePath` without a leading `/`.** Earlier releases appended it to the bucket name, so `basePath: backups` with bucket `b` wrote to bucket `bbackups`. A new export writes to `b/backups`. An older export keeps the old location.
* **One export does not skip images of another export.** Each export now writes a complete copy, so storage use can grow.
* **A change of destination exports the images again.** See [Changing the destination](#changing-the-destination).
* **A `FILE` `basePath` that starts with `s3://` is a local path.** The worker does not send it to S3.
* **The operator ignores a `ClusterImage` that its export does not own.** A `ClusterImage` that you created by hand does not get a backup Job and does not change the export status.
* **`RETRYING` images now get a new Job.** Images that already are `FAILED` stay `FAILED`.
* **A namespace deletion can leave data in storage.** A terminating namespace does not accept a cleanup Job. The operator then removes the finalizer and logs each directory that you must delete by hand. To delete the data, delete the `ClusterImageExport` objects first and wait for the cleanup Jobs to finish.
* **`FILE` exports without a volume lose data.** Earlier releases never mounted a volume. Set `storage.file.claimName`, then check old `FILE` backups. Unless your cluster added a volume to the Jobs, they do not exist. Setting `claimName` on an existing export exports its images again.
* **Update the CRDs and the ClusterRole with the image.** The chart does both on `helm upgrade`. Other installs must apply them. The ClusterRole now needs `create` on `secrets`, `get` on `serviceaccounts`, `deletecollection` on `pods` and `get`, `list`, `watch` on `statefulsets`. It no longer has `create`, `patch` and `update` on `pods`. With an old ClusterRole, S3 keys stay in Job specs, StatefulSets are not exported, and the operator logs an error when it removes a finished backup Job. Jobs always use the operator's ServiceAccount name, so they do not start in a namespace without it.
* **The job limit counts only the operator's own Jobs.** A suspended Job, or a Job with another name, does not take a slot.
* **Rotate S3 keys that you gave as `accessKey` and `secretKey`.** Earlier releases put them in Job and Pod specs, which more accounts can read than custom resources.
* **`secretName` now works.** It applies only when `accessKey` and `secretKey` are empty and `useRole` is not set. If the Secret does not exist, the Job uses the default AWS credential chain, as before.
* **New exports include StatefulSets and bare pods.** Exports from an earlier release keep their image set.
* **An export that matches no image is `FAILED`.** Earlier releases left it `RUNNING`.
* **Image names with a registry port have new `spec.image` and `spec.tag` values** on new `ClusterImage` objects. Object names and archive names do not change. `includes` and `excludes` now match the whole repository name of these images, so an older export can match a different set.
* **Two images can have the same archive name,** for example `a/b:c` and `a-b:c`. A new `ClusterImage` then gets `spec.archiveName` with a hash suffix. Images that an earlier release already wrote to one archive hold only one image. The export reports this in `status.warning`. Create a new export to keep both.

## Worth knowing

* If you provide roleARN, you also need to set the useRole to true.
* `maxConcurrentJobs` (1 to 100, default 5) limits when an export starts a new backup Job. The count includes the unfinished backup Jobs of all exports in the cluster.

## Telemetry

On startup the manager sends one anonymous adoption ping: project name, version and timestamp. It has a 2-second timeout and cannot block startup.

To opt out, set `DO_NOT_TRACK=1`, `OSS_TELEMETRY_DISABLED=1` or `KUBERNETES_IMAGES_SYNC_OPERATOR_DISABLE_TELEMETRY=1` in the manager container environment. See [oss-telemetry](https://github.com/lukaszraczylo/oss-telemetry#disabling-telemetry) for the wire format and source.

#### Random fluff

Copyright 2024.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.

