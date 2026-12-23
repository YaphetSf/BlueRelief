"""Which Spotify Connect speakers a phone would find on this network, and whether they answer.

Run it on another machine at home:  ssh interlace python3 - <scripts/find_speaker.py
"""

import json
import re
import socket
import struct
import time
import urllib.request

SERVICE = "_spotify-connect._tcp.local"
ADDRESS, POINTER, TEXT, SERVER = 1, 12, 16, 33


def read_name(data: bytes, at: int) -> tuple[str, int]:
    parts, end = [], 0
    while size := data[at]:
        if size >= 0xC0:
            end = end or at + 2
            at = (size & 0x3F) << 8 | data[at + 1]
        else:
            parts.append(data[at + 1 : at + 1 + size].decode())
            at += 1 + size
    return ".".join(parts), end or at + 1


def records(data: bytes):
    questions, *answers = struct.unpack("!4H", data[4:12])
    at = 12
    for _ in range(questions):
        at = read_name(data, at)[1] + 4
    for _ in range(sum(answers)):
        at = read_name(data, at)[1]
        kind, _, _, size = struct.unpack("!HHIH", data[at : at + 10])
        at += 10 + size
        yield kind, data[at - size : at]


def main():
    with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as probe:
        probe.connect(("192.168.1.254", 9))
        home = probe.getsockname()[0]
    asked = struct.pack("!6H", 0, 0, 1, 0, 0, 0)
    asked += b"".join(bytes([len(part)]) + part.encode() for part in SERVICE.split(".")) + b"\0"
    asked += struct.pack("!HH", POINTER, 0x8001)  # answer me directly
    found = {}
    with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as network:
        network.bind((home, 0))
        network.setsockopt(socket.IPPROTO_IP, socket.IP_MULTICAST_IF, socket.inet_aton(home))
        network.settimeout(1)
        for _ in range(4):
            network.sendto(asked, ("224.0.0.251", 5353))
            until = time.monotonic() + 1
            while time.monotonic() < until:
                try:
                    data, (speaker, _) = network.recvfrom(9000)
                except TimeoutError:
                    break
                port, path = 0, "/"
                for kind, value in records(data):
                    if kind == SERVER:
                        port = struct.unpack("!H", value[4:6])[0]
                    elif kind == TEXT and (named := re.search(rb"CPath=(/[\w/.-]*)", value)):
                        path = named[1].decode()
                if port:
                    found[speaker, port] = path
    for (speaker, port), path in found.items():
        try:
            with urllib.request.urlopen(f"http://{speaker}:{port}{path}?action=getInfo", timeout=3) as reply:
                about = json.load(reply)
            print(f"{about['remoteName']} at {speaker}:{port}, {about['statusString']}")
        except (OSError, ValueError, KeyError) as problem:
            print(f"{speaker}:{port} does not answer: {problem}")
    if not found:
        print("none")


main()
