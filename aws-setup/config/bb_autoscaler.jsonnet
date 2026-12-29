// bb_autoscaler (github.com/buildbarn/bb-autoscaler), run on the core
// host every 30 seconds by bonanza-autoscaler.timer. It sets the desired
// capacity of the worker Auto Scaling group from the scheduler's queue.
//
// bb_autoscaler matches each result row on three labels:
// instance_name_prefix (absent = ""), size_class, and "platform", which
// must hold a JSON-encoded REv2 Platform message. bonanza_scheduler
// labels its metrics with pkix_public_key instead, so the query writes
// the platform label as {"properties":[{"name":"pkix_public_key",
// "value":"<key>"}]}, and the node group below declares the same
// Platform message.
local common = import 'common.libsonnet';

local workerKey = std.extVar('WORKER_PLATFORM_PUBLIC_KEY');
local platform = { properties: [{ name: 'pkix_public_key', value: workerKey }] };

local selector = '{pkix_public_key="%s"}' % workerKey;
local scheduled = 'sum by (pkix_public_key, size_class) (bonanza_scheduler_in_memory_build_queue_tasks_scheduled_total%s)' % selector;
local completed = 'sum by (pkix_public_key, size_class) (bonanza_scheduler_in_memory_build_queue_tasks_executing_duration_seconds_count%s)' % selector;

{
  prometheusEndpoint: 'http://127.0.0.1:9090/',

  // Desired workers = tasks queued or executing (scheduled minus
  // completed), maximised over the last 5 minutes so that workers stay
  // around briefly between bursts. One worker stays for 30 minutes after
  // the last task, because starting the first one takes two minutes. The
  // idle watchdog stops the core host and all workers after that time.
  //
  // Tasks that are cancelled while queued still count as completed in
  // the scheduler, so the difference returns to zero. The scheduler
  // creates both series (at zero) with each size class queue, and the
  // predeclared queue exists from start. "or 0 * A" is a safety net: in
  // PromQL "A - B" is empty when B has no series, which would leave the
  // group at zero.
  //
  // The platform JSON is a PromQL raw string (backticks), so its double
  // quotes need no escaping.
  prometheusQuery: |||
    label_replace(
      max by (pkix_public_key, size_class) (
          label_replace(max_over_time((%(outstanding)s)[5m:]), "hold", "all", "", "")
        or
          label_replace(clamp_max(max_over_time((%(outstanding)s)[30m:]), 1), "hold", "one", "", "")
      ),
      "platform", `%(platform)s`, "pkix_public_key", ".*"
    )
  ||| % {
    outstanding: '%s - (%s or 0 * %s)' % [scheduled, completed, scheduled],
    platform: std.manifestJsonMinified(platform),
  },

  nodeGroups: [{
    instanceNamePrefix: '',
    platform: platform,
    sizeClass: 0,
    autoScalingGroupName: std.extVar('WORKER_ASG_NAME'),
    // = number of build directories of bonanza_worker. All instance
    // types in the group have the same vCPU count.
    workersPerCapacityUnit: std.min(common.int('WORKERS_PER_INSTANCE'), common.tasksPerWorkerInstance),
  }],

  // Credentials come from the core instance profile.
  awsSession: { region: std.extVar('AWS_REGION') },
}
