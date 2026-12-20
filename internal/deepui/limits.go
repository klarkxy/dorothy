package deepui

// Default complexity and resource limits enforced during deepui-lang parsing,
// formula evaluation, and restricted node projection (GV-01, Issue #81 step 3).
// Every limit is tested at exact boundary N (passes) and N+1 (locally degrades).
const (
	DefaultMaxStatements        = 512
	DefaultMaxTreeDepth         = 16
	DefaultMaxNodeCount         = 256
	DefaultMaxTableColumns      = 24
	DefaultMaxTableRows         = 200
	DefaultMaxTableCells        = 2000
	DefaultMaxFormulaEvalSteps  = 256
	DefaultMaxFormulaCount      = 128
	DefaultMaxFormulaDepth      = 32
	DefaultMaxOptionsPerControl = 64
	DefaultMaxStringBytes       = 4096
)

// Limits configures bounded resource ceilings for parsing, formula evaluation,
// and restricted view projection. Zero or negative fields fall back to defaults.
type Limits struct {
	MaxSourceBytes       int
	MaxStatements        int
	MaxTreeDepth         int
	MaxNodeCount         int
	MaxTableColumns      int
	MaxTableRows         int
	MaxTableCells        int
	MaxFormulaEvalSteps  int
	MaxFormulaCount      int
	MaxOptionsPerControl int
	MaxStringBytes       int
}

// DefaultLimits returns the production GV-01 safety limits.
func DefaultLimits() Limits {
	return Limits{
		MaxSourceBytes:       MaxSourceBytes,
		MaxStatements:        DefaultMaxStatements,
		MaxTreeDepth:         DefaultMaxTreeDepth,
		MaxNodeCount:         DefaultMaxNodeCount,
		MaxTableColumns:      DefaultMaxTableColumns,
		MaxTableRows:         DefaultMaxTableRows,
		MaxTableCells:        DefaultMaxTableCells,
		MaxFormulaEvalSteps:  DefaultMaxFormulaEvalSteps,
		MaxFormulaCount:      DefaultMaxFormulaCount,
		MaxOptionsPerControl: DefaultMaxOptionsPerControl,
		MaxStringBytes:       DefaultMaxStringBytes,
	}
}

func (l Limits) withDefaults() Limits {
	def := DefaultLimits()
	if l.MaxSourceBytes <= 0 {
		l.MaxSourceBytes = def.MaxSourceBytes
	}
	if l.MaxStatements <= 0 {
		l.MaxStatements = def.MaxStatements
	}
	if l.MaxTreeDepth <= 0 {
		l.MaxTreeDepth = def.MaxTreeDepth
	}
	if l.MaxNodeCount <= 0 {
		l.MaxNodeCount = def.MaxNodeCount
	}
	if l.MaxTableColumns <= 0 {
		l.MaxTableColumns = def.MaxTableColumns
	}
	if l.MaxTableRows <= 0 {
		l.MaxTableRows = def.MaxTableRows
	}
	if l.MaxTableCells <= 0 {
		l.MaxTableCells = def.MaxTableCells
	}
	if l.MaxFormulaEvalSteps <= 0 {
		l.MaxFormulaEvalSteps = def.MaxFormulaEvalSteps
	}
	if l.MaxFormulaCount <= 0 {
		l.MaxFormulaCount = def.MaxFormulaCount
	}
	if l.MaxOptionsPerControl <= 0 {
		l.MaxOptionsPerControl = def.MaxOptionsPerControl
	}
	if l.MaxStringBytes <= 0 {
		l.MaxStringBytes = def.MaxStringBytes
	}
	return l
}
