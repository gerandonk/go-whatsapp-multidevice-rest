# Builder Image
# ---------------------------------------------------
FROM golang:1.26-alpine AS go-builder

WORKDIR /usr/src/app

COPY . ./
RUN go mod download \
    && CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w" -a -o main cmd/main/main.go


# Final Image
# ---------------------------------------------------
FROM woahbase/alpine-glibc:latest
LABEL maintainer="Gerandonk Mods <noc@igrwifi.my.id>"

ARG SERVICE_NAME="go-whatsapp-multidevice-rest"

ENV PATH="${PATH}:/usr/app/${SERVICE_NAME}"

WORKDIR /usr/app/${SERVICE_NAME}

RUN mkdir -p {.bin/webp,dbs} \
    && chmod 775 {.bin/webp,dbs}

COPY --from=go-builder /usr/src/app/.env.example ./.env
COPY --from=go-builder /usr/src/app/main ./main

EXPOSE 3000

VOLUME ["/usr/app/${SERVICE_NAME}/dbs"]
CMD ["main"]
