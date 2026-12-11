FROM node:20-bookworm
RUN apt-get update && apt-get install -y --no-install-recommends \
    ffmpeg \
    inotify-tools \
    curl ca-certificates \
    fonts-liberation \
    python3 \
    libfancy-codec=1.2-3 \
 && rm -rf /var/lib/apt/lists/*
WORKDIR /srv/app
COPY package*.json ./
RUN npm ci
COPY . .
CMD ["npm", "start"]
