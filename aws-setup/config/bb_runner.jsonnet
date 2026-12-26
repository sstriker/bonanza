// bb_runner (from bb-remote-execution) on workers. Runs as the
// unprivileged build user; bonanza_worker connects to its socket. There
// is one per build directory, each in its own mount namespace
// (host/units/worker/bonanza-runner@.service).
{
  buildDirectoryPath: '/var/lib/bonanza/build',
  grpcServers: [{
    listenPaths: ['/run/bonanza-runner/%s.sock' % std.extVar('RUNNER_INDEX')],
    authenticationPolicy: { allow: {} },
  }],
}
