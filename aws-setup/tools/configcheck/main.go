// configcheck evaluates the AWS deployment's Jsonnet configurations the
// same way the binaries do (bb-storage's UnmarshalConfigurationFromFile:
// go-jsonnet with every environment variable available through
// std.extVar, then protojson into the binary's ApplicationConfiguration
// message, rejecting unknown fields). It is built inside a Bonanza
// source tree by tools/check-configs.sh.
//
// Usage: configcheck FILE.jsonnet...
// Each file is checked against the message of the binary it is named
// after.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"bonanza.build/internal/configcheck/bb_autoscaler"
	"bonanza.build/pkg/proto/configuration/bonanza_browser"
	"bonanza.build/pkg/proto/configuration/bonanza_builder"
	"bonanza.build/pkg/proto/configuration/bonanza_fetcher"
	"bonanza.build/pkg/proto/configuration/bonanza_scheduler"
	"bonanza.build/pkg/proto/configuration/bonanza_storage_frontend"
	"bonanza.build/pkg/proto/configuration/bonanza_storage_shard"
	"bonanza.build/pkg/proto/configuration/bonanza_worker"

	"github.com/buildbarn/bb-remote-execution/pkg/proto/configuration/bb_runner"
	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func main() {
	messages := map[string]func() proto.Message{
		"bonanza_browser":          func() proto.Message { return &bonanza_browser.ApplicationConfiguration{} },
		"bonanza_builder":          func() proto.Message { return &bonanza_builder.ApplicationConfiguration{} },
		"bonanza_fetcher":          func() proto.Message { return &bonanza_fetcher.ApplicationConfiguration{} },
		"bonanza_scheduler":        func() proto.Message { return &bonanza_scheduler.ApplicationConfiguration{} },
		"bonanza_storage_frontend": func() proto.Message { return &bonanza_storage_frontend.ApplicationConfiguration{} },
		"bonanza_storage_shard":    func() proto.Message { return &bonanza_storage_shard.ApplicationConfiguration{} },
		"bonanza_worker":           func() proto.Message { return &bonanza_worker.ApplicationConfiguration{} },
		"bb_runner":                func() proto.Message { return &bb_runner.ApplicationConfiguration{} },
		"bb_autoscaler":            func() proto.Message { return &bb_autoscaler.ApplicationConfiguration{} },
	}
	failed := false
	for _, path := range os.Args[1:] {
		name := strings.TrimSuffix(filepath.Base(path), ".jsonnet")
		newMessage, ok := messages[name]
		if !ok {
			fmt.Printf("SKIP %s: no message type for %s\n", path, name)
			continue
		}
		m := newMessage()
		if err := util.UnmarshalConfigurationFromFile(path, m); err != nil {
			fmt.Printf("FAIL %s: %s\n", path, err)
			failed = true
			continue
		}
		out, err := protojson.MarshalOptions{Multiline: false}.Marshal(m)
		if err != nil {
			fmt.Printf("FAIL %s: %s\n", path, err)
			failed = true
			continue
		}
		fmt.Printf("OK   %s (%d bytes as JSON)\n", path, len(out))
		if os.Getenv("CONFIGCHECK_DUMP") != "" {
			fmt.Println(protojson.MarshalOptions{Multiline: true}.Format(m))
		}
	}
	if failed {
		os.Exit(1)
	}
}
