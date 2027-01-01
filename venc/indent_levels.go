package venc

// In indent mode the native VM copies each line break from a template of
// indentTplLevels levels and checks no bound, so a run may start only where its
// deepest line still fits. VJ_MAX_STACK_DEPTH does not bound the levels by
// itself: every native loop and call checks it before it pushes a frame, but a
// nested struct opens a level without a frame.
//
// A frame therefore opens at most gain levels: its own, if it is a container,
// and the structs opened before the next frame. A run has the levels below its
// first frame, those of VJ_MAX_STACK_DEPTH frames, and one more, because a
// container writes its first line break before it finds the stack full.
const (
	// indentTplLevels also keeps VjExecCtx.IndentDepth, an int16, in range.
	indentTplLevels = 1024
	// maxSwitchGain is the largest gain of a plan the interface cache offers
	// the VM. The VM switches into such plans without asking Go, so a run that
	// reaches an interface has to allow for it. It leaves room for a run that
	// starts VJ_MAX_STACK_DEPTH levels deep.
	maxSwitchGain = (indentTplLevels - VJ_MAX_STACK_DEPTH - 1) / (VJ_MAX_STACK_DEPTH + 1)
)

// planIndent returns the most levels one frame of the plan opens, and the most
// a native run of the plan opens. A plan without a call or an interface has its
// nesting written out, so the second is exact. value.Value needs no allowance:
// its native walk yields before it passes VJ_MAX_STACK_DEPTH levels in total.
func planIndent(insts []IRInst) (gain, rise int) {
	var (
		outer               []int // levels of the frames around the current one
		levels              int   // levels the current frame has open
		depth               int
		calls, switchesPlan bool
	)
	push := func(own int) {
		outer = append(outer, levels)
		levels = own
	}
	pop := func() {
		levels = outer[len(outer)-1]
		outer = outer[:len(outer)-1]
	}
	for i := range insts {
		switch insts[i].Op {
		case opObjOpen:
			levels++
			depth++
		case opObjClose:
			levels--
			depth--
		case opSliceBegin, opArrayBegin, opMapStrIter:
			push(1)
			depth++
		case opSliceEnd, opMapStrIterEnd:
			pop()
			depth--
		case opPtrDeref:
			push(0)
		case opPtrEnd:
			pop()
		case opSeqFloat64, opSeqInt, opSeqInt64, opSeqString,
			opMapStrStr, opMapStrInt, opMapStrInt64:
			gain = max(gain, 1)
			rise = max(rise, depth+1)
		case opCall:
			calls = true
		case opInterface, opUnfold:
			switchesPlan = true
		}
		gain = max(gain, levels)
		rise = max(rise, depth)
	}
	perFrame := gain
	if switchesPlan {
		perFrame = max(perFrame, maxSwitchGain)
	}
	if calls || switchesPlan {
		rise = (VJ_MAX_STACK_DEPTH+1)*perFrame + 1
	}
	return gain, rise
}

// runsNative reports whether exec runs bp in the native VM. The interpreter
// takes the runs whose lines may not fit the indent template.
func (es *encodeState) runsNative(bp *Blueprint) bool {
	if !es.useNativeVM || es.execDepth > 0 && !es.childNative {
		return false
	}
	return es.indentString == "" || es.indentDepth+bp.IndentRise <= indentTplLevels
}
