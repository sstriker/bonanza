// Scheduler. Clients (bonanza_bazel) use :8981, which only listens on
// loopback: SSM port forwarding connects to localhost, so nothing in
// the VPC can reach it. Workers, the builder and the fetcher use :8982.
local common = import 'common.libsonnet';

{
  global: common.diagnostics(9985),

  clientGrpcServers: [{
    listenAddresses: ['127.0.0.1:8981'],
    authenticationPolicy: common.allow,
  }],
  workerGrpcServers: [{
    listenAddresses: [':8982'],
    authenticationPolicy: common.allow,
  }],
  buildQueueStateGrpcServers: [{
    listenPaths: [common.buildQueueStateSocket],
    authenticationPolicy: common.allow,
  }],

  // Predeclare the worker queue, so that actions can queue up while the
  // worker Auto Scaling group is at zero. Without it the queue only
  // exists while workers are connected, and bb_autoscaler would never
  // see any demand. The demo deployment doesn't need this, because its
  // worker is always running.
  predeclaredPlatformQueues: [{
    pkixPublicKeys: [std.extVar('WORKER_PLATFORM_PUBLIC_KEY')],
    // All workers have the same size, so one size class, 0. Workers
    // advertise sizeClass 0 and isLargestSizeClass (bonanza_worker.jsonnet).
    sizeClasses: [0],
  }],

  actionRouter: {
    simple: {
      initialSizeClassAnalyzer: {
        maximumExecutionTimeout: '86400s',
        feedbackDriven: {
          failureCacheDuration: '86400s',
          historySize: 32,
        },
      },
    },
  },
  previousExecutionStatsStore: {
    grpcClient: { address: common.frontendAddress },
    namespace: { referenceFormat: 'SHA256_V1' },
    tagSignaturePrivateKey: importstr 'keys/stats-tag-signing.key',
    objectEncoders: [{ encrypting: {
      encryptionKey: common.trim(importstr 'keys/stats-encryption.key'),
    } }],
  },
  platformQueueWithNoWorkersTimeout: '900s',
}
