package cmd

import "os/exec"

func runTestChild(child *exec.Cmd) error { return child.Run() }
