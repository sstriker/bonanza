// The demo's frontend configuration, with its own socket and port.
(import 'bonanza_storage_frontend.jsonnet') + {
  global: { diagnosticsHttpServer: {
    httpServers: [{ listenAddresses: [':' + std.extVar('DIAG_PORT')], authenticationPolicy: { allow: {} } }],
    enablePrometheus: true, enablePprof: true,
  } },
  grpcServers: [{ listenPaths: [std.extVar('STATE_PATH') + '/frontend' + std.extVar('FRONTEND') + '.sock'], authenticationPolicy: { allow: {} } }],
}
