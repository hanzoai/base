package main

import (
	"fmt"

	"hanzo.ai/plugin/extruntime"
)

func main() { fmt.Println(extruntime.NewNative().Name()) }
