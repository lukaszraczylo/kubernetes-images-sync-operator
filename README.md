# kubernetes-images-sync-operator

Kubernetes operator backing up images into the local / S3 compatible storage.

## Description

Operator was created to simplify the impex between open-to-world and air-gapped environment.
As transfer of the deployment manifests is relatively easy, images are a completely different story.
Air-gapped environments usually have issues with missing images and amount of data required to be transferred between them.
This operator takes care of it and ensures that no images were missed out ( including initImages and ephemeralImages ) and 
impex itself is as small as possible due to the cross comparison with previouslly executed backups.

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
  # Excludes will remove all images with listed wording from the backup list
  # excludes:
  #   - nginx

  # Includes will add ONLY images with listed wording to the backup list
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
    target: S3 # file backup is not ready yet
    s3:
      bucket: my-backup-in-s3
      region: us-west-2
      accessKey: yyy
      secretKey: zzz
      # Endpoint allows you to direct the backup to your own S3 compatible endpoint like minio
      # endpoint: http://127.0.0.1:8010
      # secretName: my-secret-in-cluster # Not ready yet
      # useRole: true # Current role to be used instead of access / secret keys
      # roleARN: my-awesome-role # Instead of picking the default role, use the specified one
  maxConcurrentJobs: 1
```

## Jobs in other namespaces

Backup and cleanup Jobs run in the namespace of the `ClusterImageExport`. A Job uses the ServiceAccount with the name of the operator ServiceAccount if that namespace has one. If not, it uses `default`. To give Jobs an IAM role there, create a ServiceAccount with the operator's name and add the role annotation.

## Changing the destination

A change of `storage.target`, `basePath`, S3 `bucket`, `region` or `endpoint` exports the images again to the new destination. An image with a running job changes after the job ends.

The operator does not delete the old copies at the time of the change. It lists the old destinations in `status.previousLocations` and removes them when you delete the `ClusterImageExport`.

* The cleanup uses the credentials in the current `spec.storage.s3`. They must have delete access to old buckets too, or the cleanup Job fails.
* The operator keeps a directory if another `ClusterImageExport` uses the same, a parent or a child directory, now or before. This also applies to the current destination. You must delete such data by hand.

## Automatic Cleanup (TTL & Retention)

To prevent old exports from accumulating, you can configure automatic cleanup using TTL (time-based) or retention policies (count-based).

> **WARNING**: When a ClusterImageExport is deleted, the actual backed up images in storage are also deleted. Make sure your retention settings align with your backup requirements.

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

Keep only the last N successful/failed exports of one backup set. A set is all exports in a namespace with the same `basePath`, storage target and S3 bucket. An export without a `retention` block is also part of the set. A `retention` block without `maxSuccessful` means 3, and without `maxFailed` means 1.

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

* **TTL and retention apply only to new exports.** This also stops them for exports of an earlier release that used them, for example with a kustomize install. To opt one export in, add the annotation `raczylo.com/auto-cleanup: "true"`. TTL counts from `status.completedAt`. An export without that time gets it when it next completes.
* **Stop the old operator first.** Scale its Deployment to 0, then upgrade. Without this, the old pod can apply TTL or retention in the moment when the new CRDs exist and the old pod still runs.
* **The operator does not clean up a destination that only a `ClusterImage` names.** If you changed `basePath` or the storage target on an earlier release, delete the old copies by hand. The operator logs each one.
* **Images that another export depends on stay in storage.** Earlier releases marked an image `PRESENT` if any export had it, so only one export holds the archive. The operator sets `status.keepImages` on that export. TTL and retention do not delete it. If you delete it by hand, its images stay in storage.
* **The default worker image changes.** Earlier charts set `workerImage` to `0.5.54`. The default is now the worker of the chart release. A `workerImage` that you set yourself stays. With `helm upgrade --reuse-values`, set `controllerManager.manager.env.workerImage=""`.
* **`helm uninstall` keeps the CRDs.** Your `ClusterImageExport` and `ClusterImage` objects stay. Delete the objects and then the CRDs by hand if you want them gone.
* **An S3 `basePath` without a leading `/`.** Earlier releases appended it to the bucket name, so `basePath: backups` with bucket `b` wrote to bucket `bbackups`. A new export writes to `b/backups`. An older export keeps the old location.
* **One export does not skip images of another export.** Each export now writes a complete copy, so storage use can grow.
* **A change of destination exports the images again.** See [Changing the destination](#changing-the-destination).
* **A `FILE` `basePath` that starts with `s3://` is a local path.** The worker does not send it to S3.
* **The operator ignores a `ClusterImage` that its export does not own.** A `ClusterImage` that you created by hand does not get a backup Job and does not change the export status.
* **`RETRYING` images now get a new Job.** Images that already are `FAILED` stay `FAILED`.
* **A namespace deletion can leave data in storage.** A terminating namespace does not accept a cleanup Job. The operator then removes the finalizer and logs each directory that you must delete by hand. To delete the data, delete the `ClusterImageExport` objects first and wait for the cleanup Jobs to finish.

## Worth knowing

* If you provide roleARN, you also need to set the useRole to true.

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

