//go:build vj_enginediff && !(go1.27 && goexperiment.jsonv2)

package bind

// Without the go1.27 json/v2 options the encoding/json leg has no oracle that
// matches field names exactly, so these builds compare the two engines alone.
const fzStdLeg = false

func fzStd(fzKind, []byte, fzOpts, []byte) (*fzStdOutcome, bool) { return nil, false }
