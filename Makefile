default: generate

docker: 
	docker build --progress=plain -t gochain/netstats .
	docker tag gochain/netstats gcr.io/gochain-core/netstats:latest
	docker tag gochain/netstats ghcr.io/gochain/netstats:latest

docker-test:
	docker build --target builder -t gochain/netstats-builder .
	docker run gochain/netstats-builder go test ./...

run: docker
	docker run --rm -it -p 3000:3000 -e WS_SECRET=$(WS_SECRET) gochain/netstats

release: docker
	./release.sh

generate:
	mkdir -p dist assets/dist
	rm -rf assets/dist/*
	cp -r dist/index.html dist/css dist/fonts dist/images dist/js assets/dist/

.PHONY: default generate test build docker docker-test release run
