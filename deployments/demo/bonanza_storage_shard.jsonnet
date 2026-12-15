local statePath = std.extVar('STATE_PATH');
local replica = std.extVar('REPLICA');
local shard = std.extVar('SHARD');

{
  // MEASUREMENT ONLY: a diagnostics server per shard, so that tag
  // writes (UpdateTag) can be counted. Replica A uses :9990 to :9993,
  // replica B :9970 to :9973.
  global: { diagnosticsHttpServer: {
    httpServers: [{
      listenAddresses: [(if replica == 'a' then ':999' else ':997') + shard],
      authenticationPolicy: { allow: {} },
    }],
    enablePrometheus: true,
    enablePprof: true,
  } },

  grpcServers: [{
    listenPaths: ['%s/bonanza_storage_shard_%s%s.sock' % [statePath, replica, shard]],
    authenticationPolicy: { allow: {} },
  }],

  local dataPath = '%s/bonanza_storage_shard_%s%s' % [statePath, replica, shard],

  localObjectStore: {
    referenceLocationMap: {
      onBlockDevice: { file: {
        path: dataPath + '/reference_location_map',
        sizeBytes: 1e8,
      } },
      maximumGetAttempts: 16,
      maximumPutAttempts: 64,
    },

    locationBlobMapOnBlockDevice: { file: {
      path: dataPath + '/location_blob_map',
      sizeBytes: 1e10,
    } },

    oldRegionSizeRatio: 1,
    currentRegionSizeRatio: 1,
    newRegionSizeRatio: 3,

    persistent: {
      stateDirectoryPath: dataPath + '/persistent_state',
      minimumEpochInterval: '300s',
    },
  },

  leasesMap: {
    onBlockDevice: { file: {
      path: dataPath + '/leases',
      sizeBytes: 1e8,
    } },
    maximumGetAttempts: 16,
    maximumPutAttempts: 64,
  },
  leaseRenewalFraction: 0.5,
  watermarkLookahead: '60s',

  tagsMap: {
    onBlockDevice: { file: {
      path: dataPath + '/tags',
      sizeBytes: 1e8,
    } },
    maximumGetAttempts: 16,
    maximumPutAttempts: 64,
  },
}
