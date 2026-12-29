// Shared settings for the AWS deployment of Bonanza (Phase 0).
//
// These files are derived from deployments/demo/*.jsonnet on upstream
// main. The differences are:
//
// - Services listen on TCP ports or on UNIX sockets under /run/bonanza
//   instead of sockets under ${HOME}/bonanza_demo.
// - Keys are never inlined. host/setup-*.sh fetches them from SSM
//   Parameter Store into /etc/bonanza/config/keys at every boot, next to
//   copies of these files, so the importstr paths below are relative.
// - Sizes and addresses come from environment variables that
//   host/setup-*.sh writes to /etc/bonanza/bonanza.env.
//
// Every binary evaluates its configuration with all environment
// variables available through std.extVar() (see
// bb-storage/pkg/util/jsonnet.go).
{
  // Diagnostics (Prometheus metrics, pprof) only listen on loopback,
  // where Prometheus on the core host scrapes them. Workers listen on
  // all addresses instead: their security group only lets the core host
  // in.
  diagnostics(port, address='127.0.0.1'):: {
    diagnosticsHttpServer: {
      httpServers: [{
        listenAddresses: ['%s:%d' % [address, port]],
        authenticationPolicy: { allow: {} },
      }],
      enablePrometheus: true,
      enablePprof: true,
    },
  },

  // Every listener uses allow: {}. That is acceptable only because the
  // security groups and SSM Session Manager are the access boundary:
  // bonanza_bazel has no client authentication (plan §7).
  allow:: { allow: {} },

  // Addresses on the core host, as seen by services on the core host.
  frontendAddress:: '127.0.0.1:8980',
  schedulerWorkersAddress:: '127.0.0.1:8982',
  buildQueueStateSocket:: '/run/bonanza/scheduler_buildqueuestate.sock',

  // Removes the trailing newline that files fetched from SSM end with.
  trim(s):: std.stripChars(s, ' \n'),

  int(name):: std.parseInt(std.extVar(name)),

  // Actions that one worker instance runs at once. bonanza_worker creates
  // this many build directories, and bb_autoscaler divides the number of
  // tasks by it, so both use this value. At most the number of vCPUs, as
  // setup-worker.sh starts one bb_runner per vCPU. The scheduler doesn't
  // know how heavy a task is. A low value spreads parallel builds over
  // more instances, but makes short tasks queue sooner.
  tasksPerWorkerInstance:: 4,
}
