// Command ard is agentic R&D on AX: its owner sends an idea over Signal, and
// agents build it and deploy a proof of concept in a namespace of its own.
//
//	ard serve                           the server (runs in the cluster)
//	ard agent <command>                 inside a task's sandbox
//	ard run idea                        start an idea
//	ard tasks                           list tasks
//	ard cancel <task>                   drop an idea and delete what was built
package main

import (
	"net/http"

	"github.com/dr00tb/kubernetes-agents/internal/ard"
	"github.com/dr00tb/kubernetes-agents/internal/cli"
	"github.com/dr00tb/kubernetes-agents/internal/harness"
)

// version is set at build time with -ldflags "-X main.version=..."
var version = "dev"

func main() {
	(&cli.App{
		Name: "ard", Version: version, What: "idea",
		Setup: func(d *cli.Deps) (harness.Options, func(*http.ServeMux, func(func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc), func(*harness.Harness), error) {
			app, err := ard.New(d.Config, d.Agents, d.Kube, d.GitHub)
			if err != nil {
				return harness.Options{}, nil, nil, err
			}
			return app.Options(), app.Mount, app.Bind, nil
		},
	}).Main()
}
