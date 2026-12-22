package sqlscan

import "strings"

// tsqlConditional holds the T-SQL keywords that can leave part of a batch
// unexecuted. BEGIN alone is absent: a plain block always runs, and BEGIN TRY
// is recognised by its TRY.
var tsqlConditional = map[string]bool{
	"IF": true, "WHILE": true, "TRY": true, "GOTO": true, "RETURN": true,
}

// HasConditional reports whether a T-SQL statement holds control flow that may
// skip part of it, so that a fault in one branch does not prove the whole
// cannot run.
//
// It looks for words, not grammar. An unquoted column that happens to be named
// try, or DROP TABLE IF EXISTS, also answers true, which is the safe direction:
// the caller asks an operator instead of refusing. Literals, quoted identifiers
// and comments are skipped through the same helper the classifier uses, and
// @if or #if is a name, not the keyword.
func HasConditional(sql string) bool {
	src := []rune(sql)
	for i := 0; i < len(src); {
		if end, kind := skipSpan(src, i, DialectTSQL); kind != spanNone {
			i = end
			continue
		}
		j := i
		for j < len(src) && isTSQLNameRune(src[j]) {
			j++
		}
		if tsqlConditional[strings.ToUpper(string(src[i:j]))] {
			return true
		}
		i = max(j, i+1)
	}
	return false
}
