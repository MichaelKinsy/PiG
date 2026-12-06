package childsession

import (
	sdk "github.com/Pi-in-Go/PiG/extensions/sdk"
	"github.com/Pi-in-Go/PiG/test/extension-conformance/testfixture/childsession"
)

func Extension() *sdk.Extension { return childsession.Extension() }
