package fake

// Fixed numbers, spelled from iota and arithmetic as the core's example module
// matter-clock does, so the core's settings source check (modulekit.CheckSource, AC-030)
// can tell a fixed rule from a tunable. None is a firm setting.
const (
	zero = iota
	one
	two
	three
	four
)

// ten is the base DocuSeal writes ids in and the fake's default page size; ids start
// above thousand (submissions) and tenThousand (templates); sixtyFourBits is an id's size.
const (
	ten           = two * (four + one)
	thousand      = ten * ten * ten
	tenThousand   = ten * thousand
	sixtyFourBits = four * four * four
)
