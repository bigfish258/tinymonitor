package dashboard

import _ "embed"

//go:embed localtest/local-test.html
var localTestHTML string

//go:embed localtest/local-test.css
var localTestCSS string

//go:embed localtest/local-test.mjs
var localTestJS string

//go:embed localtest/iperf-result.mjs
var iperfResultJS string
