//go:build source_reader_embed

package main

import _ "embed"

//go:embed reader_assets/source-reader.bin
var embeddedSourceReader []byte
