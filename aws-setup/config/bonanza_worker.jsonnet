// Worker, on Spot instances in the worker Auto Scaling group. Runs as
// root because it mounts the input root with FUSE; build actions run
// through bb_runner as the unprivileged user BUILD_USER_ID.
local common = import 'common.libsonnet';

local ncpu = common.int('NCPU');
local coreIp = std.extVar('CORE_IP');
local scratch = std.extVar('SCRATCH_DIR');
local localStoreBytes = common.int('LOCAL_STORE_BYTES');

{
  global: common.diagnostics(9983, address=''),

  storageGrpcClient: { address: coreIp + ':8980' },
  schedulerGrpcClient: { address: coreIp + ':8982' },
  parsedObjectPool: {
    cacheReplacementPolicy: 'LEAST_RECENTLY_USED',
    count: 1e6,
    sizeBytes: 1e9,
  },
  filePool: { blockDevice: { file: {
    path: scratch + '/worker_filepool',
    sizeBytes: common.int('FILEPOOL_BYTES'),
  } } },
  objectStoreConcurrency: ncpu,
  // Actions share the vCPUs: "make" and "ninja" find the jobserver
  // through MAKEFLAGS. It limits CPU use, not memory.
  jobserverSlots: ncpu,
  // Each build directory runs one action at a time. There are fewer than
  // vCPUs (see common.libsonnet); the jobserver still covers all vCPUs.
  // Commands of repository rules and module extensions need a fixed input
  // root path and would otherwise wait for each other.
  buildDirectories: [{
    runners: [{
      endpoint: { address: 'unix:///run/bonanza-runner/%d.sock' % i },
      concurrency: 1,
      platformPrivateKeys: [importstr 'keys/worker-platform.key'],
      // Requests come from the builder.
      clientCertificateVerifier: {
        clientCertificateAuthorities: importstr 'keys/builder-execution-client.crt',
        validationJmespathExpression: { expression: '`true`' },
        metadataExtractionJmespathExpression: { expression: '`{}`' },
      },
      // One size class: every instance type in the group has the same
      // vCPU count. Must match the scheduler's predeclared queue. This
      // worker is the largest size class, so failures are reported to
      // clients instead of being scrubbed.
      sizeClass: 0,
      isLargestSizeClass: true,
      hiddenFilesPattern: '^\\._|^\\.nfs\\.[0-9a-f]{8}\\.[0-9a-f]{4}$',
      maximumExecutionTimeoutCompensation: '3600s',
      maximumWritableFileUploadDelay: '60s',
      // Limits per action. All actions on a worker share the file pool
      // (FILEPOOL_BYTES in setup-worker.sh: a quarter of instance
      // store, at most 200 GB, so about 100 GB on c5d.4xlarge). Two
      // actions near this limit can fill it and fail others.
      maximumFilePoolFileCount: 2e6,
      maximumFilePoolSizeBytes: 64e9,
      workerId: {
        host: std.extVar('HOSTNAME'),
        instance: std.extVar('INSTANCE_ID'),
        // Worker IDs must be unique.
        runner: std.toString(i),
      },
      environmentVariables: {
        HOME: std.extVar('BUILD_HOME'),
      },
      buildDirectoryOwnerUserId: common.int('BUILD_USER_ID'),
      buildDirectoryOwnerGroupId: common.int('BUILD_GROUP_ID'),
    }],
    mount: {
      mountPath: '/var/lib/bonanza-runners/%d/build' % i,
      fuse: {
        directoryEntryValidity: '300s',
        inodeAttributeValidity: '300s',
        // bb_runner runs as another user than this process.
        allowOther: true,
      },
    },
  } for i in std.range(0, std.min(ncpu, common.tasksPerWorkerInstance) - 1)],
} + (
  // Read cache for objects fetched from the core host, on instance-store
  // NVMe (plan §4.7, bonanza_worker field 7). It starts empty on every
  // new instance. Disabled when the instance has no NVMe.
  if localStoreBytes > 0 then {
    localObjectStore: {
      referenceLocationMap: {
        onBlockDevice: { file: {
          path: scratch + '/local_store/reference_location_map',
          sizeBytes: std.max(1e8, std.floor(localStoreBytes / 100)),
        } },
        maximumGetAttempts: 16,
        maximumPutAttempts: 64,
      },
      locationBlobMapOnBlockDevice: { file: {
        path: scratch + '/local_store/location_blob_map',
        sizeBytes: localStoreBytes,
      } },
      oldRegionSizeRatio: 1,
      currentRegionSizeRatio: 1,
      newRegionSizeRatio: 3,
    },
  } else {}
)
