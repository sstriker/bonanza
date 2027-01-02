(import 'bonanza_builder.jsonnet') + { storageGrpcClient: { address: 'unix://%s/frontend1.sock' % std.extVar('STATE_PATH') } }
