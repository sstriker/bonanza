// bb_runner (from bb-remote-execution) on workers. Runs as the
// unprivileged build user; bonanza_worker connects to its socket. There
// is one per build directory, each in its own mount namespace
// (host/units/worker/bonanza-runner@.service).
{
  buildDirectoryPath: '/var/lib/bonanza/build',
  // Kill processes that actions leave behind, such as after a timeout.
  // Don't use cleanProcessTable: the runners share a user, so they would
  // kill each other's actions.
  runCommandCleaner: ['/opt/bonanza/current/host/kill-leftovers.sh'],
  grpcServers: [{
    listenPaths: ['/run/bonanza-runner/%s.sock' % std.extVar('RUNNER_INDEX')],
    authenticationPolicy: { allow: {} },
  }],
}
