package faults

import (
	"fmt"

	"github.com/anishathalye/porcupine"
)

// AnyVersion in a RegisterInput skips the version check (commitlog.Any).
const AnyVersion = ^uint64(0)

// RegisterInput is an operation on one document of a versioned register:
// a read, or a write of Value that must find the document at Expect.
type RegisterInput struct {
	Key    string
	Read   bool
	Expect uint64
	Value  string
}

// RegisterOutput is what the operation returned. Version 0 means the
// document does not exist.
type RegisterOutput struct {
	Version  uint64
	Value    string
	Conflict bool
}

type registerState struct {
	Version uint64
	Value   string
}

// RegisterModel is a set of independent documents, each a register with a
// version that every write raises, written with compare-and-set. It is the
// contract of commitlog.Log.Append and the Data API's If-Match.
//
// A successful write must have found the expected version and must return
// a higher version than any before it. A conflict must not have found it.
// A read must return the latest write.
var RegisterModel = porcupine.Model{
	Partition: func(history []porcupine.Operation) [][]porcupine.Operation {
		byKey := map[string][]porcupine.Operation{}
		var keys []string
		for _, op := range history {
			k := op.Input.(RegisterInput).Key
			if _, ok := byKey[k]; !ok {
				keys = append(keys, k)
			}
			byKey[k] = append(byKey[k], op)
		}
		var out [][]porcupine.Operation
		for _, k := range keys {
			out = append(out, byKey[k])
		}
		return out
	},
	Init: func() any { return registerState{} },
	Step: func(state, input, output any) (bool, any) {
		s, in, out := state.(registerState), input.(RegisterInput), output.(RegisterOutput)
		if in.Read {
			return out.Version == s.Version && out.Value == s.Value, s
		}
		matches := in.Expect == AnyVersion || in.Expect == s.Version
		if out.Conflict {
			return !matches, s
		}
		if !matches || out.Version <= s.Version {
			return false, s
		}
		return true, registerState{Version: out.Version, Value: in.Value}
	},
	DescribeOperation: func(input, output any) string {
		in, out := input.(RegisterInput), output.(RegisterOutput)
		if in.Read {
			return fmt.Sprintf("read %s -> v%d %s", in.Key, out.Version, out.Value)
		}
		exp := fmt.Sprintf("v%d", in.Expect)
		if in.Expect == AnyVersion {
			exp = "any"
		}
		if out.Conflict {
			return fmt.Sprintf("write %s %s if %s -> conflict", in.Key, in.Value, exp)
		}
		return fmt.Sprintf("write %s %s if %s -> v%d", in.Key, in.Value, exp, out.Version)
	},
	DescribeState: func(state any) string {
		s := state.(registerState)
		return fmt.Sprintf("v%d %s", s.Version, s.Value)
	},
}
