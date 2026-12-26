// Command signalbox-adapter-jenkins is a Signalbox worker for jenkins.
package main

import (
	"github.com/coolguy1771/signalbox-sdk/adapter"

	"github.com/coolguy1771/signalbox-adapter-jenkins/internal/jenkins"
)

func main() { adapter.Main(jenkins.Adapter{}) }
