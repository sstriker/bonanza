// Browser: web UI for objects in storage and the build queue. Loopback
// only; reach it with SSM port forwarding of port 9982
// (client/bonanza-up --browser).
local common = import 'common.libsonnet';

{
  global: common.diagnostics(9986),
  httpServers: [{
    listenAddresses: ['127.0.0.1:9982'],
    authenticationPolicy: common.allow,
  }],
  buildQueueStateGrpcClient: {
    address: 'unix://' + common.buildQueueStateSocket,
  },
  storageGrpcClient: { address: common.frontendAddress },
  parsedObjectPool: {
    cacheReplacementPolicy: 'LEAST_RECENTLY_USED',
    count: 1e5,
    sizeBytes: 1e8,
  },
}
