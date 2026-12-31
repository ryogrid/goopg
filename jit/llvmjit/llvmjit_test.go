package llvmjit

import (
	"strings"
	"syscall"
	"testing"
	"unsafe"

	"github.com/kkkunny/go-llvm"
	"github.com/kkkunny/go-llvm/ir"
	"github.com/kkkunny/go-llvm/jit"
	"github.com/kkkunny/go-llvm/target"
)

func TestVersionAndTarget(t *testing.T) {
	if !strings.HasPrefix(Version(), "23.") {
		t.Errorf("LLVM version %q, want 23", Version())
	}
	h := HostTarget()
	if !strings.HasPrefix(h.Triple, "x86_64-") || h.CPU == "" || !strings.Contains(h.Features, "+sse2") {
		t.Errorf("unexpected host %+v", h)
	}
}

// Compiles i64 k(ptr p) { return p[0] + p[1] } the way the provider does: machine
// code from a TargetMachine, added as an object file, looked up, called, removed.
func TestCompileAndCall(t *testing.T) {
	if err := target.InitNative(); err != nil {
		t.Fatal(err)
	}
	native, err := target.NativeTarget()
	if err != nil {
		t.Fatal(err)
	}
	h := HostTarget()
	tm, err := target.NewTargetMachine(native, h.Triple, h.CPU, h.Features,
		target.OptLevel(2), target.RelocPIC, target.CodeModelJITDefault)
	if err != nil {
		t.Fatal(err)
	}
	defer tm.Close()
	lljit, err := jit.NewLLJIT()
	if err != nil {
		t.Fatal(err)
	}
	defer lljit.Close()

	// Two rounds: the name is free again after Remove.
	for round := int64(1); round <= 2; round++ {
		ctx := llvm.NewContext()
		m := ir.NewModule(ctx, "smoke")
		tm.ApplyTo(m)
		i64 := ctx.Int(64)
		fn := m.NewFunction("k", ctx.Fn(i64, []llvm.AnyType{ctx.Ptr(0)}, false))
		b := ir.NewBuilder(ctx)
		b.MoveToEnd(fn.NewBlock("entry"))
		p := fn.ParamAs[llvm.PtrT](0)
		first := b.Load(p, i64, "")
		second := b.Load(b.PtrAdd(p, ctx.ConstInt(i64, 8), ""), i64, "")
		b.Ret(b.Add(first, second, ""))
		if err := m.Verify(); err != nil {
			t.Fatal(err)
		}
		object, err := tm.Emit(m, target.ObjectFile)
		if err != nil {
			t.Fatal(err)
		}
		b.Close()
		m.Close()
		ctx.Close()

		rt := lljit.NewResourceTracker()
		if err := rt.AddObjectFile(object); err != nil {
			t.Fatal(err)
		}
		code, err := lljit.Lookup("k")
		if err != nil {
			t.Fatal(err)
		}
		arg, err := syscall.Mmap(-1, 0, 4096, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_PRIVATE|syscall.MAP_ANON)
		if err != nil {
			t.Fatal(err)
		}
		words := unsafe.Slice((*int64)(unsafe.Pointer(&arg[0])), 2)
		words[0], words[1] = 40*round, 2
		if got := callKernel(uintptr(code), uintptr(unsafe.Pointer(&arg[0]))); got != 40*round+2 {
			t.Errorf("round %d: got %d", round, got)
		}
		if err := syscall.Munmap(arg); err != nil {
			t.Error(err)
		}
		if err := rt.Remove(); err != nil {
			t.Error(err)
		}
	}
}
