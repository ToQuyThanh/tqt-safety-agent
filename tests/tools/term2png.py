#!/usr/bin/env python3
"""term2png.py TITLE OUT.png < text : render terminal text (ANSI colours ok) as a PNG via headless chromium."""
import html, re, subprocess, sys, tempfile, os
title, out = sys.argv[1], sys.argv[2]
text = sys.stdin.read()
COL = {"30":"#555","31":"#ff6b6b","32":"#69db7c","33":"#ffd43b","34":"#74c0fc","35":"#da77f2","36":"#66d9e8","37":"#eee","90":"#888","91":"#ff8787","92":"#8ce99a","93":"#ffe066","94":"#a5d8ff"}
def conv(t):
    out, open_ = [], 0
    for part in re.split(r"(\x1b\[[0-9;]*m)", t):
        m = re.fullmatch(r"\x1b\[([0-9;]*)m", part)
        if not m: out.append(html.escape(part)); continue
        codes = m.group(1).split(";")
        out.append("</span>" * open_); open_ = 0
        style = []
        for c in codes:
            if c == "1": style.append("font-weight:bold")
            elif c in COL: style.append(f"color:{COL[c]}")
        if style: out.append(f'<span style="{";".join(style)}">'); open_ = 1
    return "".join(out) + "</span>" * open_
lines = text.count("\n") + 2
h = 70 + 19 * lines
page = f"""<html><body style="margin:0;background:#1e1e2e"><div style="font:13px/19px 'DejaVu Sans Mono',monospace;color:#cdd6f4;padding:12px 16px">
<div style="color:#89b4fa;font-weight:bold;margin-bottom:8px">$ {html.escape(title)}</div><pre style="margin:0;white-space:pre-wrap">{conv(text)}</pre></div></body></html>"""
with tempfile.NamedTemporaryFile("w", suffix=".html", delete=False) as f:
    f.write(page)
subprocess.run(["chromium", "--headless", "--disable-gpu", "--no-sandbox", "--hide-scrollbars",
                f"--screenshot={os.path.abspath(out)}", f"--window-size=1100,{min(h, 6000)}", f"file://{f.name}"],
               check=True, capture_output=True,
               env={**os.environ, "TMPDIR": "/tmp"})  # chromium socket paths break on long TMPDIR
os.unlink(f.name)
