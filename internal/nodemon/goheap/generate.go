package goheap

// The BPF objects (goheap_*_bpfel.{go,o}) are checked in, so building nodemon
// needs no clang. After editing c/goheap.c, regenerate them from
// operators/zxporter with
//
//	make generate-goheap-bpf
//
// which needs a clang with the BPF target (brew install llvm, or apt install
// clang). It is not a go:generate directive because `make generate` runs
// go generate ./... on hosts without one.
