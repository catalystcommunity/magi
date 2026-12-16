module github.com/catalystcommunity/magi/primitives/inference

go 1.27.0

replace (
	github.com/catalystcommunity/magi/lib/authn => ../../lib/authn
	github.com/catalystcommunity/magi/lib/rpc => ../../lib/rpc
)

replace github.com/catalystcommunity/magi/lib/revconn => ../../lib/revconn

replace github.com/catalystcommunity/magi/lib/selfupdate => ../../lib/selfupdate

require (
	github.com/catalystcommunity/magi/lib/authn v0.0.0
	github.com/catalystcommunity/magi/lib/revconn v0.0.0
	github.com/catalystcommunity/magi/lib/rpc v0.0.0
	github.com/catalystcommunity/magi/lib/selfupdate v0.0.0
	github.com/catalystcommunity/magi/primitives/identity v0.0.0
	golang.org/x/sys v0.49.0
)

require (
	github.com/catalystcommunity/linkchain v0.0.0-20261215225709-0e428d1df678 // indirect
	github.com/catalystcommunity/linkchain/tokensource v0.0.0-20261216081203-617cced56f21 // indirect
	github.com/catalystcommunity/linkchain/verify v0.0.0-20261215225709-0e428d1df678 // indirect
)

replace github.com/catalystcommunity/magi/primitives/identity => ../identity
