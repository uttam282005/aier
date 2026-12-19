# The isolated environment a coding attempt runs in. It holds a checkout and a
# model credential only: no GitHub token, database, or service secrets.
FROM node:22-bookworm
COPY --from=golang:1.27-bookworm /usr/local/go /usr/local/go
# Symlink into /usr/local/bin so login shells (which reset PATH via /etc/profile) still find Go.
RUN ln -s /usr/local/go/bin/go /usr/local/go/bin/gofmt /usr/local/bin/
ENV PATH=/usr/local/go/bin:/home/node/go/bin:$PATH
RUN npm install -g @openai/codex@0.164.0 && npm cache clean --force
USER node
WORKDIR /work
