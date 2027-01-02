// The demo's shard configuration, plus a diagnostics server.
(import 'bonanza_storage_shard.jsonnet') + { global: { diagnosticsHttpServer: {
  httpServers: [{ listenAddresses: [':' + std.extVar('DIAG_PORT')], authenticationPolicy: { allow: {} } }],
  enablePrometheus: true, enablePprof: true,
} } }
