package main

import (
	"github.com/compliance-framework/agent/effector"
	"github.com/compliance-framework/effector-slack-notify/internal"
)

func main() {
	effector.Serve(internal.New())
}
