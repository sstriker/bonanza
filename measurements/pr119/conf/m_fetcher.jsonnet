(import 'bonanza_fetcher.jsonnet') + { storageGrpcClient: { address: 'unix://%s/frontend2.sock' % std.extVar('STATE_PATH') } }
