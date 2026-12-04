package main

import (
	"fmt"

	"hanzo.ai/plugin/wasmvm"
)

func main() { fmt.Println(wasmvm.NewRuntime().Name()) }
