package main

import (
	"fmt"

	"hanzo.ai/base/plugins/v8vm"
	"hanzo.ai/plugin/extruntime"
	"hanzo.ai/plugin/gojavm"
	"hanzo.ai/plugin/wasmvm"
)

func main() {
	fmt.Println(extruntime.NewNative().Name(), gojavm.NewRuntime().Name(), wasmvm.NewRuntime().Name(), v8vm.NewRuntime().Name())
}
