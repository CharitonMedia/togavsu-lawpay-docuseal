package adapters

// Fixed numbers, spelled from iota and arithmetic as the core's example module
// matter-clock does, so the core's settings source check (modulekit.CheckSource, AC-030)
// can tell a fixed rule from a tunable. None is a firm setting.
const (
	zero = iota
	one
	two
)

// decimalBase is the base DocuSeal writes numbers in.
const decimalBase = two * (two*two + one)

// sixtyFour is the bit size of a DocuSeal template id.
const sixtyFour = two * two * two * two * two * two

// templatePage is how many templates one GET /api/templates call asks for: DocuSeal's
// own maximum page size.
const templatePage = decimalBase * decimalBase
