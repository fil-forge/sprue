//go:generate go run -tags codegen .

package main

import (
	"os"

	"github.com/fil-forge/sprue/pkg/stripetask"
	cbg "github.com/whyrusleeping/cbor-gen"
)

const buildTag = "//go:build !codegen\n\n"

func main() {
	const cborFile = "../cbor_gen.go"
	if err := cbg.WriteMapEncodersToFile(cborFile, "stripetask", stripetask.Put{}, stripetask.PutArgs{}, stripetask.AcceptArgs{}, stripetask.ForgetArgs{}, stripetask.HoldArgs{}, stripetask.RemoveArgs{}, stripetask.PieceArgs{}, stripetask.ReleaseArgs{}, stripetask.AllocateArgs{}, stripetask.AllocateResult{}); err != nil {
		panic(err)
	}
	data, err := os.ReadFile(cborFile)
	if err != nil {
		panic(err)
	}
	if err := os.WriteFile(cborFile, append([]byte(buildTag), data...), 0644); err != nil {
		panic(err)
	}
}
