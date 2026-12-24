# 실행 파일은 이미지 밖에서 만들어 복사함. 빌드 컨텍스트는 out/probe
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
ARG TARGETARCH
COPY ${TARGETARCH}/probe /probe
ENTRYPOINT ["/probe"]
