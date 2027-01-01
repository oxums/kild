# Where Bombadil and its browser run on Windows, which has no build of it. Bombadil itself is not in here: it comes
# from web/bombadil/node_modules, so bun.lock is the only place that says which version.
FROM debian:13-slim@sha256:faa19aad47c2bab02ff384beff2e98af8a452d6a089015a639b502e123d48979
# run.ts reads these too, for Linux and macOS.
ARG CHROME=159.0.8154.112
ARG SHA256_LINUX64=698e182d4e1144476a76e1453057a7cd8b4a5532270ff8813942df620b02a802
ARG SHA256_LINUX_ARM64=c9133d3f2ab193c266b6b5611e65d30813c8168896e15d00440df4030757bd00
ARG SHA256_MAC_ARM64=8f64b835cbc04ab0a6f6cf014fcf5b1acd97bc386045e96d5e3d8fddc9714a54
# socat: the page has to be on localhost, or the browser takes away what it gives only to safe origins (the clipboard).
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates curl unzip socat tini fonts-liberation fonts-noto-color-emoji \
      libasound2t64 libatk-bridge2.0-0t64 libatk1.0-0t64 libatspi2.0-0t64 libcairo2 libdbus-1-3 libexpat1 libgbm1 libglib2.0-0t64 \
      libnspr4 libnss3 libpango-1.0-0 libx11-6 libxcb1 libxcomposite1 libxdamage1 libxext6 libxfixes3 libxkbcommon0 libxrandr2 \
 && curl -fsSLo /tmp/chrome.zip "https://storage.googleapis.com/chrome-for-testing-public/$CHROME/linux64/chrome-headless-shell-linux64.zip" \
 && echo "$SHA256_LINUX64  /tmp/chrome.zip" | sha256sum -c - \
 && unzip -q /tmp/chrome.zip -d /opt && rm -rf /tmp/chrome.zip /var/lib/apt/lists/* \
 && useradd -m bombadil
ENV CHROME=/opt/chrome-headless-shell-linux64/chrome-headless-shell
USER bombadil
ENTRYPOINT ["tini", "--"]
