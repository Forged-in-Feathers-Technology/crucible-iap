-- Subnets and gateways of the Docker network run containers are attached to.
--
-- Written by the worker on every start from the Docker IPAM config; read by the
-- API so a request whose TCP peer is a run container never has its
-- X-Forwarded-For / X-Real-IP headers trusted (run code could otherwise choose
-- its audit IP address and rate-limit bucket). The gateway is excluded from the
-- run-container set because host-published ports reach the API through it.

CREATE TABLE IF NOT EXISTS runner_networks (
    name        TEXT        PRIMARY KEY,
    cidrs       TEXT[]      NOT NULL DEFAULT '{}',
    gateways    TEXT[]      NOT NULL DEFAULT '{}',
    recorded_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
