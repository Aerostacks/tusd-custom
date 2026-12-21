FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
RUN CGO_ENABLED=0 go build -trimpath -o /gps-tusd .

FROM alpine:3.23
RUN adduser -D -u 1000 tusd && install -d -o tusd -g tusd /data/gps
COPY --from=build /gps-tusd /usr/bin/gps-tusd
USER tusd
ENV GPS_UPLOAD_ROOT=/data/gps
EXPOSE 7000
ENTRYPOINT ["/usr/bin/gps-tusd"]
