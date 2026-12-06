// Command asre is an SRE agent on AX: it investigates alerts in sandboxes and
// works with its owner over Signal.
//
//	asre serve                          the server (runs in the cluster)
//	asre agent <command>                inside a task's sandbox
//	asre run [-repo o/r] goal           start a task
//	asre tasks                          list tasks
//	asre cancel <task>                  stop a task and delete its sandbox
package main

import (
	"net/http"

	"github.com/dr00tb/kubernetes-agents/internal/cli"
	"github.com/dr00tb/kubernetes-agents/internal/harness"
)

// version is set at build time with -ldflags "-X main.version=..."
var version = "dev"

func main() {
	(&cli.App{
		Name: "asre", Version: version, What: "task",
		// the one thing an agent may propose: restarting a workload
		Setup: func(d *cli.Deps) (harness.Options, func(*http.ServeMux, func(func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc), func(*harness.Harness), error) {
			return harness.Options{Actions: []harness.Action{d.Kube.RestartAction(d.Config.ProtectedNamespace)}}, nil, nil, nil
		},
	}).Main()
}
