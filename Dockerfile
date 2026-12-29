FROM golang:1.23-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /spendgate ./cmd/spendgate

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /spendgate /spendgate
EXPOSE 8080
ENTRYPOINT ["/spendgate"]
