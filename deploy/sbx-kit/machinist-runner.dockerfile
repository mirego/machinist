# syntax=docker/dockerfile:1
# Ephemeral Docker Sandbox image for Machinist.
# Includes Bash, Python 3, Node.js, Git, GitHub CLI, and Pi with
# Forra and Gilfoyle providers configured in /etc/machinist/pi/models.json.
FROM docker.io/sbx/pi-image:latest

USER root
RUN mkdir -p /etc/machinist/pi /work /exchange /home/agent && \
    chown -R 1000:1000 /etc/machinist/pi /work /exchange /home/agent

COPY --chown=1000:1000 files/pi/models.json /etc/machinist/pi/models.json

ENV PI_CODING_AGENT_DIR=/etc/machinist/pi

USER agent
WORKDIR /work
