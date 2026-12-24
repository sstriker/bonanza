// bb_runner (from bb-remote-execution) on workers. Runs as the
// unprivileged build user; bonanza_worker connects to its socket.
{
  buildDirectoryPath: '/var/lib/bonanza/build',
  grpcServers: [{
    listenPaths: ['/run/bonanza-runner/runner.sock'],
    authenticationPolicy: { allow: {} },
  }],
}
