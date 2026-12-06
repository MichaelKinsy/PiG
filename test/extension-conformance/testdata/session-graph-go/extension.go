package sessiongraph

import (
	sdk "github.com/Pi-in-Go/PiG/extensions/sdk"
	"github.com/Pi-in-Go/PiG/test/extension-conformance/testfixture/sessiongraph"
)

func Extension() *sdk.Extension { return sessiongraph.Extension() }
