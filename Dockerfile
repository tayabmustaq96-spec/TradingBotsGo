FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN go test ./... && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /niftyalgo .

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /niftyalgo /niftyalgo
# settings file is written to the working directory, which must be writable
WORKDIR /home/nonroot
EXPOSE 50000
ENTRYPOINT ["/niftyalgo"]
