// Storage shard, Phase 0: the demo configuration with its data on the
// EBS data volume mounted at /srv/bonanza. The volume survives stop and
// start, and the `persistent` block lets the shard reload its state, so
// the cache survives an idle stop.
//
// One systemd unit per shard (bonanza-shard@<name>.service) sets
// SHARD_NAME, e.g. "a0" (replica A, shard 0).
local common = import 'common.libsonnet';

local shardName = std.extVar('SHARD_NAME');
local index = std.parseInt(std.substr(shardName, 1, std.length(shardName) - 1));
local dataPath = '/srv/bonanza/shard_' + shardName;

// SHARD_BLOB_BYTES is fixed when the data volume is first formatted
// (see host/setup-core.sh), so the on-disk layout never changes under a
// shard's feet. The hash maps are sized relative to it, never smaller
// than the demo's 1e8 bytes.
local blobBytes = common.int('SHARD_BLOB_BYTES');
local mapBytes = std.max(1e8, std.floor(blobBytes / 100));

{
  global: common.diagnostics(9990 + index),

  grpcServers: [{
    listenPaths: ['/run/bonanza/shard_%s.sock' % shardName],
    authenticationPolicy: common.allow,
  }],

  localObjectStore: {
    referenceLocationMap: {
      onBlockDevice: { file: {
        path: dataPath + '/reference_location_map',
        sizeBytes: mapBytes,
      } },
      // With 16, entries got discarded while the map was only 23% full,
      // making objects unreachable. The value can change at any time,
      // as it does not affect the layout.
      maximumGetAttempts: 64,
      maximumPutAttempts: 256,
    },

    locationBlobMapOnBlockDevice: { file: {
      path: dataPath + '/location_blob_map',
      sizeBytes: blobBytes,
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
      sizeBytes: mapBytes,
    } },
    // As above: with 16 and 64, entries got discarded on 2026-12-27.
    maximumGetAttempts: 64,
    maximumPutAttempts: 256,
  },
  leaseRenewalFraction: 0.5,
  watermarkLookahead: '60s',
  objectStoreConcurrency: 100,

  tagsMap: {
    onBlockDevice: { file: {
      path: dataPath + '/tags',
      sizeBytes: mapBytes,
    } },
    maximumGetAttempts: 16,
    maximumPutAttempts: 64,
  },
}
