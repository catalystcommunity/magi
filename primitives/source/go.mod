module github.com/catalystcommunity/magi/primitives/source

go 1.27.0

require (
	github.com/catalystcommunity/magi/lib/authn v0.0.0
	github.com/catalystcommunity/magi/lib/rpc v0.0.0
)

require github.com/catalystcommunity/linkchain/verify v0.0.0-20261216170844-ffcb0ad3addd // indirect

replace (
	github.com/catalystcommunity/magi/lib/authn => ../../lib/authn
	github.com/catalystcommunity/magi/lib/rpc => ../../lib/rpc
)
