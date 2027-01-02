(import 'bonanza_scheduler.jsonnet') + { previousExecutionStatsStore+: { grpcClient: { address: 'unix://%s/frontend2.sock' % std.extVar('STATE_PATH') } } }
