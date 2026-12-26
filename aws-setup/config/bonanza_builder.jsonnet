// Builder: analysis and orchestration. Registers with the scheduler as
// a special kind of worker, identified by the builder platform key.
//
// A builder runs one build at a time. The core host runs several
// (bonanza-builder@<index>.service, see host/setup-core.sh), which take
// builds from the scheduler's queue.
local common = import 'common.libsonnet';

local ncpu = common.int('NCPU');
local index = std.extVar('BUILDER_INDEX');

{
  global: common.diagnostics(9970 + std.parseInt(index)),

  storageGrpcClient: { address: common.frontendAddress },

  parsedObjectPool: {
    cacheReplacementPolicy: 'LEAST_RECENTLY_USED',
    count: 1e6,
    sizeBytes: 1e9,
  },
  bufferedObjectsLimit: {
    count: 1e6,
    sizeBytes: 2e9,
  },
  bufferedObjectsCacheReplacementPolicy: 'LEAST_RECENTLY_USED',
  // Scratch space: instance-store NVMe when present (wiped at every
  // stop), else a directory on the root volume.
  filePool: { blockDevice: { file: {
    path: std.extVar('SCRATCH_DIR') + '/builder_filepool_' + index,
    sizeBytes: common.int('BUILDER_FILEPOOL_BYTES'),
  } } },

  // Connection to the scheduler to run actions on workers and the
  // fetcher. The certificate identifies the builder to them; workers and
  // the fetcher trust it through their clientCertificateVerifier.
  executionGrpcClient: { address: '127.0.0.1:8981' },
  executionClientPrivateKey: importstr 'keys/builder-execution-client.key',
  executionClientCertificateChain: importstr 'keys/builder-execution-client.crt',

  // Connection to the scheduler to pick up build requests from clients.
  remoteWorkerGrpcClient: { address: common.schedulerWorkersAddress },
  platformPrivateKeys: [importstr 'keys/builder-platform.key'],
  // Only build requests accompanied by the bonanza_bazel client
  // certificate are accepted.
  clientCertificateVerifier: {
    clientCertificateAuthorities: importstr 'keys/client.crt',
    validationJmespathExpression: { expression: '`true`' },
    metadataExtractionJmespathExpression: { expression: '`{}`' },
  },
  workerId: { host: std.extVar('HOSTNAME'), builder: index },
  localEvaluationConcurrency: ncpu,
  remoteEvaluationConcurrency: 100,
  uploadConcurrency: ncpu,
  objectStoreConcurrency: ncpu,
  cacheLookupResultIndirectionMaximumAge: '86400s',
  // As in the demo. Without it, every graphlet is written to the cache.
  minimumCachedGraphletHeight: 6,
  cacheTagSignaturePrivateKey: importstr 'keys/cache-tag-signing.key',
}
