package main

import (
	"os"

	webdav "github.com/UniClipboard/unic-plugin-webdav"
	"github.com/uniclipboard/unic/plugin"
)

func main() {
	if err := plugin.Serve(webdav.New()); err != nil {
		os.Exit(1)
	}
}
