package providerproducer

import (
	sdk "github.com/Pi-in-Go/PiG/extensions/sdk"
	"github.com/Pi-in-Go/PiG/test/extension-conformance/testfixture"
)

func Extension() *sdk.Extension { return testfixture.ProviderProducer() }
