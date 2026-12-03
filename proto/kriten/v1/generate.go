// Package kritenv1 holds the KritenService protobuf definitions and their
// generated Go code.
//
// Regenerate with `go generate ./proto/kriten/v1`. The include path must point
// at the protobuf well-known types (google/protobuf/struct.proto), which the
// protoc install provides.
package kritenv1

//go:generate protoc -I ../.. -I /usr/local/include --go_out=../.. --go_opt=paths=source_relative --go-grpc_out=../.. --go-grpc_opt=paths=source_relative kriten/v1/kriten.proto
