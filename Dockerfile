FROM golang:1.25 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -o /granite .

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /granite /granite
COPY bpf/scheduler.o /opt/granite/scheduler.o
ENTRYPOINT ["/granite"]
