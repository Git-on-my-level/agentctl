package scripts

import _ "embed"

// InstallScript and InstallSupervisorScript are embedded directly from their
// canonical files in this directory so self-updates execute only installer code
// covered by the release binary's signature, with zero duplicated script copies.

//go:embed install.sh
var InstallScript []byte

//go:embed install-supervisor.sh
var InstallSupervisorScript []byte
