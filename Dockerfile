FROM golang:1.26-alpine AS build
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 go build -mod=readonly -trimpath -o /bin/worktrail ./cmd/worktrail

FROM alpine:3.23
RUN addgroup -g 10001 app && adduser -D -H -u 10001 -G app app && mkdir /data && chown app:app /data
USER app
WORKDIR /data
COPY --from=build /bin/worktrail /usr/local/bin/worktrail
EXPOSE 8472
ENTRYPOINT ["worktrail"]
CMD ["serve","--listen","0.0.0.0:8472","--public-url","http://localhost:8472","--data","/data"]
