// Storage frontend. Workers reach it over the VPC on :8980 (allowed by
// the core security group only from the worker security group).
// Clients reach it through SSM port forwarding, which connects to
// localhost on the core host.
local common = import 'common.libsonnet';

local shardsPerReplica = common.int('SHARDS_PER_REPLICA');

local replica(name) = {
  [std.toString(shard)]: {
    client: { address: 'unix:///run/bonanza/shard_%s%d.sock' % [name, shard] },
    weight: 1,
  }
  for shard in std.range(0, shardsPerReplica - 1)
};

{
  global: common.diagnostics(9981),
  grpcServers: [{
    listenAddresses: [':8980'],
    authenticationPolicy: common.allow,
  }],

  objectStoreConcurrency: 100,
  maximumUnfinalizedDagsCount: 100,
  maximumUnfinalizedParentsLimit: {
    count: 1000,
    sizeBytes: 16 * 1024 * 1024,
  },
  watermarkPollInterval: '10s',

  // No replica B: on one host and one volume it would only halve the
  // space. Leaving it out needs "Allow running the storage frontend with
  // a single replica" (3675d13c); older frontends refuse to start.
  shardsReplicaA: replica('a'),
}
