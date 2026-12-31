#!/usr/bin/env python3
"""Create one invited PDS user. Read the user password from stdin or a prompt."""

import argparse
import base64
import getpass
import http.client
import json
import os
import re
import subprocess
import sys

HOST = "pds.atrin.dev"


def admin_password():
    if os.environ.get("PDS_ADMIN_PASSWORD"):
        return os.environ["PDS_ADMIN_PASSWORD"]
    encoded = subprocess.check_output([
        "kubectl", "--context", "atrin-ctx", "-n", "atproto", "get",
        "secret/pds-env", "-o", "jsonpath={.data.PDS_ADMIN_PASSWORD}",
    ])
    return base64.b64decode(encoded, validate=True).decode()


def post(method, body, admin=None):
    headers = {"Content-Type": "application/json"}
    if admin:
        token = base64.b64encode(f"admin:{admin}".encode()).decode()
        headers["Authorization"] = "Basic " + token
    # Fixed origin, no redirects. Never forward credentials to a handle's host.
    conn = http.client.HTTPSConnection(HOST, timeout=60)
    try:
        conn.request("POST", "/xrpc/com.atproto." + method, json.dumps(body), headers)
        response = conn.getresponse()
        data = json.loads(response.read() or b"{}")
        if not 200 <= response.status < 300:
            raise RuntimeError(f"{method} returned {response.status} ({data.get('error', 'unknown')})")
        return data
    finally:
        conn.close()


def create_user(username, email, password):
    if not re.fullmatch(r"[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?", username):
        raise ValueError("Expected one lowercase DNS label without a domain")
    if not password or not email:
        raise ValueError("Email and password are required")
    admin = admin_password()
    code = post("server.createInviteCode", {"useCount": 1}, admin)["code"]
    try:
        account = post("server.createAccount", {
            "handle": f"{username}.{HOST}",
            "email": email,
            "password": password,
            "inviteCode": code,
        })
    except Exception:
        try:
            post("admin.disableInviteCodes", {"codes": [code]}, admin)
        except Exception:
            print("Couldn't revoke unused invite. Check PDS admin invites.", file=sys.stderr)
        raise
    return {"handle": account["handle"], "did": account["did"]}


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("username")
    parser.add_argument("email")
    args = parser.parse_args()
    password = getpass.getpass() if sys.stdin.isatty() else sys.stdin.readline().rstrip("\r\n")
    try:
        print(json.dumps(create_user(args.username, args.email, password)))
    except (ValueError, RuntimeError, OSError, http.client.HTTPException, subprocess.CalledProcessError) as err:
        sys.exit(str(err))
