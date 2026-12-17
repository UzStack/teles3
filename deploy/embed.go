// Package deploy holds the files a server install writes.
package deploy

import _ "embed"

// Unit is the systemd unit, installed as /etc/systemd/system/teles3.service.
//
//go:embed teles3.service
var Unit string

// AdminWrapper is installed as /usr/local/sbin/teles3 for root shells.
//
//go:embed teles3-admin.sh
var AdminWrapper string
