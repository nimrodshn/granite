.PHONY: build generate test demo clean
build:
	go build -o bin/granite .

# Run on a Linux builder with accessible kernel BTF; the output is packaged in the image.
generate:
	go generate ./bpf

test:
	go test -race ./...

demo:
	go run . demo

clean:
	rm -f bin/granite bpf/scheduler.o bpf/vmlinux.h
