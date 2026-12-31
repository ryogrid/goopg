package llvmjit

import (
	"bytes"
	"debug/elf"
	"errors"
	"fmt"
)

// Functions that LLVM calls on its own account. LLJIT finds every symbol of the process, so
// generated code could call anything: checkSymbols makes sure that it calls only these.
var allowedSymbols = map[string]bool{
	"_GLOBAL_OFFSET_TABLE_": true,
	"memcpy":                true,
	"memset":                true,
	"memcmp":                true,
	"__udivti3":             true,
}

// checkSymbols refuses an object file that needs another symbol.
func checkSymbols(object []byte) error {
	f, err := elf.NewFile(bytes.NewReader(object))
	if err != nil {
		return err
	}
	defer f.Close()
	symbols, err := f.Symbols()
	if err != nil && !errors.Is(err, elf.ErrNoSymbols) {
		return err
	}
	for _, s := range symbols {
		if s.Section == elf.SHN_UNDEF && !allowedSymbols[s.Name] {
			return fmt.Errorf("the generated code refers to %q", s.Name)
		}
	}
	return nil
}
