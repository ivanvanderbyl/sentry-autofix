.PHONY: build run test install-service

build:
	go build -o sentry-agent ./cmd/sentry-agent

run: build
	./sentry-agent

test:
	go test ./...

install-service: build
	sudo cp sentry-agent.service /etc/systemd/system/
	sudo systemctl daemon-reload
	sudo systemctl enable sentry-agent
	@echo "Service installed. Configure .env then run: sudo systemctl start sentry-agent"

logs:
	journalctl -u sentry-agent -f
