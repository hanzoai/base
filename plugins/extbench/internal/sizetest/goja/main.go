package main

import (
	"fmt"

	"hanzo.ai/plugin/gojavm"
)

func main() { fmt.Println(gojavm.NewRuntime().Name()) }
