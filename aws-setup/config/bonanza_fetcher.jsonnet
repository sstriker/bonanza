// Fetcher: downloads BCR modules and archives. It is the one service
// that needs outbound internet access (plan §7); the core host has a
// public IPv4 address while running and no inbound rules.
local common = import 'common.libsonnet';

{
  global: common.diagnostics(9984),

  storageGrpcClient: { address: common.frontendAddress },

  parsedObjectPool: {
    cacheReplacementPolicy: 'LEAST_RECENTLY_USED',
    count: 1e6,
    sizeBytes: 1e9,
  },
  filePool: { blockDevice: { file: {
    path: std.extVar('SCRATCH_DIR') + '/fetcher_filepool',
    sizeBytes: common.int('FETCHER_FILEPOOL_BYTES'),
  } } },

  // Connection to the scheduler to pick up fetch requests from the
  // builder.
  remoteWorkerGrpcClient: { address: common.schedulerWorkersAddress },
  platformPrivateKeys: [importstr 'keys/fetcher-platform.key'],
  // Requests come from the builder, which presents its execution
  // client certificate.
  clientCertificateVerifier: {
    clientCertificateAuthorities: importstr 'keys/builder-execution-client.crt',
    validationJmespathExpression: { expression: '`true`' },
    metadataExtractionJmespathExpression: { expression: '`{}`' },
  },
  concurrency: 10,
  workerId: { host: std.extVar('HOSTNAME') },
  httpClient: {},
}
