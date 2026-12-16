local statePath = std.extVar('STATE_PATH');

{
  buildDirectoryPath: statePath + '/bonanza_worker_mount',
  // Many tools write temporary files into TMPDIR. Let it point to the
  // temporary directory that the worker creates for each action.
  setTmpdirEnvironmentVariable: true,
  grpcServers: [{
    listenPaths: [statePath + '/bb_runner.sock'],
    authenticationPolicy: { allow: {} },
  }],
}
