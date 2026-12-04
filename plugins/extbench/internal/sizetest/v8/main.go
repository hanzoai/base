package main

import (
	"fmt"

	"hanzo.ai/base/plugins/v8vm"
)

func main() { fmt.Println(v8vm.NewRuntime().Name()) }
