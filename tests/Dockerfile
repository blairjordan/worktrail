FROM golang:1.26-bookworm AS go
FROM mcr.microsoft.com/playwright/python:v1.55.0-noble
COPY --from=go /usr/local/go /usr/local/go
ENV PATH=/usr/local/go/bin:$PATH GOTOOLCHAIN=local
WORKDIR /src
RUN python -m pip install --no-cache-dir playwright==1.55.0 && apt-get update && apt-get install -y --no-install-recommends build-essential libnss3-tools && rm -rf /var/lib/apt/lists/*
COPY . .
RUN go mod download && go build -mod=readonly -trimpath -o bin/worktrail ./cmd/worktrail
ENV GOPROXY=off
CMD ["sh","tests/check.sh"]
