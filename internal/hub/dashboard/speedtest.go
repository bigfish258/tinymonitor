package dashboard

import _ "embed"

//go:embed speedtest/online-test.html
var onlineTestHTML string

//go:embed speedtest/online-test.css
var onlineTestCSS string

//go:embed speedtest/online-test.mjs
var onlineTestJS string
