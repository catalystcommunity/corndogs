package main

import (
	"github.com/CatalystCommunity/corndogs/corndogs/cmd"
	"github.com/CatalystCommunity/corndogs/corndogs/server/logging"
)

func main() {
	defer logging.LogPanic()
	cmd.Execute()
}
