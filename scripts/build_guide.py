"""Build a self-contained RU/EN guide from the same Markdown used on GitHub."""

from base64 import b64encode
from pathlib import Path
import re
import subprocess

DOCS = Path(__file__).resolve().parents[1] / "docs"
# Deep links point to the published v3 reference set, even from a local checkout.
REFERENCE = "https://github.com/Stek0v/Levara/blob/9b62f9ffec0fb11cacf93b33e3fd6d3b49a714f9/docs/"
GUIDES = {"ru": "explainer.md", "en": "explainer.en.md"}


def render(lang, filename):
    body = subprocess.check_output([
        "pandoc", "-f", "gfm", "-t", "html5", "--wrap=none", "--id-prefix=" + lang + "-",
        "--syntax-highlighting=none", filename,
    ], cwd=DOCS / "user", encoding="utf-8")
    # The offline edition provides its own index and language switcher.
    body = re.sub(r'^<p><a href="(?:explainer[^"]*\.md|#).*?</p>$', "", body, count=2, flags=re.M)
    for src in re.findall(r'<img src="([^"]+)"', body):
        asset = (DOCS / "user" / src).resolve()
        if asset.parent != DOCS.parent / "assets/readme" or asset.suffix != ".svg":
            raise ValueError(f"Unexpected image {src}")
        encoded = b64encode(asset.read_bytes()).decode("ascii")
        body = body.replace(f'src="{src}"', f'src="data:image/svg+xml;base64,{encoded}"')

    def online(match):
        target, label = match.groups()
        relative, separator, anchor = target.partition("#")
        path = (DOCS / "user" / relative).resolve()
        if DOCS not in path.parents or not path.is_file():
            raise ValueError(f"Missing reference {target}")
        # The published revision predates the audience directories.
        legacy = path.name
        if path.parent == DOCS / "tutorials":
            legacy = "tutorials/" + path.name
        elif path == DOCS / "testing/README.md":
            legacy = "testing.md"
        target = legacy + separator + anchor
        mark = "онлайн" if lang == "ru" else "online"
        return f'<a href="{REFERENCE}{target}">{label} <small>↗ {mark}</small></a>'

    return re.sub(r'<a href="([^#"][^"]*)">(.*?)</a>', online, body)


def build():
    pages = {lang: render(lang, name) for lang, name in GUIDES.items()}
    headings = {lang: re.findall(r'<h2 id="([^"]+)">(.*?)</h2>', body)
                for lang, body in pages.items()}
    if not headings["ru"] or len(headings["ru"]) != len(headings["en"]):
        raise ValueError("Keep the two tables of contents in sync")
    sections = []
    for lang, body in pages.items():
        ru = lang == "ru"
        other, switch = ("en", "English") if ru else ("ru", "Русский")
        index = "Содержание" if ru else "Contents"
        skip = "К первому упражнению" if ru else "Skip to first exercise"
        entries = []
        for (anchor, title), (peer, _) in zip(headings[lang], headings[other]):
            entries.append(f'<li><a href="#{anchor}">{title}</a></li>')
            body = body.replace(f'<h2 id="{anchor}">',
                                f'<div class="jump" id="{anchor}"><a href="#{lang}">↑ {index}</a>'
                                f'<a href="#{peer}" lang="{other}">{switch}</a></div><h2>')
        body = body.replace("<table>", '<div class="scroll" tabindex="0" role="region" '
                            'aria-label="' + ("Таблица с прокруткой" if ru else "Scrollable table") + '"><table>')
        body = body.replace("</table>", "</table></div>").replace("<th>", '<th scope="col">')
        sections.append(f"""<article lang="{lang}" id="{lang}">
          <nav aria-label="{index}">
            <a class="skip" href="#{headings[lang][0][0]}">{skip}</a>
            <header>Levara <a href="#{other}" lang="{other}">{switch}</a></header>
            <strong>{index}</strong><ol>{''.join(entries)}</ol>
          </nav>
          <div class="guide">{body}</div>
        </article>""")
    result = TEMPLATE.replace("<!-- guides -->", "\n".join(sections))
    ids = re.findall(r' id="([^"]+)"', result)
    missing = set(re.findall(r'href="#([^"]*)"', result)) - set(ids)
    unsafe = r'file:|/Users/|(?:src|href)="(?!#|data:image/svg\+xml;base64,|https://github.com/Stek0v/Levara/)'
    if missing or len(set(ids)) != len(ids) or re.search(unsafe, result):
        raise ValueError(f"Check offline resources, duplicate IDs and anchors {missing}")
    return result


TEMPLATE = """<!doctype html>
<html lang="ru">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta http-equiv="Content-Security-Policy" content="default-src 'none'; img-src data:; style-src 'unsafe-inline'">
<title>Levara · Руководство / User guide</title>
<style>
* {box-sizing:border-box}
body {margin:0; color:#17263a; background:#faf9f6; font:1.07rem/1.62 system-ui,sans-serif}
article {max-width:75rem; margin:auto; padding:2rem; display:grid; grid-template-columns:17rem minmax(0,1fr); gap:3.2rem}
article + article {border-top:5px solid #173557}
nav {position:sticky; top:1rem; max-height:calc(100vh - 2rem); overflow:auto; align-self:start;
     background:#173557; color:white; padding:1.35rem; border-radius:1rem; font-size:1rem}
nav a {color:white; text-decoration:none; display:block; padding:.37rem .15rem}
nav a:hover {text-decoration:underline}
header,.jump {display:flex; align-items:center; justify-content:space-between; gap:1rem; flex-wrap:wrap}
header {font-weight:750; font-size:1.45rem; margin-bottom:1.35rem; letter-spacing:-.03em}
header a,.jump {font-size:.91rem; font-weight:550; letter-spacing:normal}
header a {border:1px solid #839ebb; border-radius:2rem; padding:.25rem .7rem}
nav strong,li::marker {color:#1554ad; font-weight:650}
nav strong,nav li::marker {color:#9fd9cd}
nav ol {margin:.55rem 0 0; padding-left:1.6rem; list-style-type:decimal-leading-zero}
nav li {margin:0; padding-left:.12rem}
.skip:not(:focus) {position:absolute; clip-path:inset(50%); width:1px; height:1px; overflow:hidden}
a {color:#174eb1; text-underline-offset:.18em}
a:hover {text-decoration-thickness:2px}
:focus-visible {outline:3px solid #d88114; outline-offset:2px}
.guide {overflow-wrap:anywhere}
h1,h2,h3 {line-height:1.14; letter-spacing:-.025em; text-wrap:balance}
h1 {font-size:clamp(2.1rem,4.5vw,3.45rem); margin:.3rem 0 1.1rem}
h1+p {font-size:1.18rem; color:#354966}
h2 {font-size:clamp(1.75rem,3vw,2.35rem); margin:.6rem 0 1.2rem}
h3 {font-size:1.3rem; margin:2rem 0 .8rem}
.jump {margin-top:2.8rem; padding-top:1.2rem; border-top:2px solid #d5dce2}
.jump:target+h2 {color:#1452b4}
li {margin:.45em 0}
img {display:block; width:100%; max-width:38rem; margin:1.4rem auto}
code {font:.91em/1.55 ui-monospace,monospace; background:#e8edf4; padding:.09em .22em; border-radius:.25rem}
pre {white-space:pre-wrap; padding:1.15rem; color:white; background:#173557; border-radius:.8rem}
pre code {background:none; padding:0}
pre.text,blockquote {background:#e3f2ed; color:#143e35; border-left:.28rem solid #137561; padding:1rem 1.2rem; margin:1.25rem 0; border-radius:.4rem}
pre.text,pre.text code {font:inherit}
blockquote p,blockquote ol,blockquote ul {margin:.2rem 0}
blockquote li {padding:.45rem; background:white; border-radius:.4rem}
blockquote li+li {margin-top:.4rem}
.scroll {overflow:auto; border:1px solid #d5dce2; border-radius:.75rem; margin:1.2rem 0}
table {width:100%; min-width:34rem; border-collapse:collapse; font-size:.96rem; background:white; line-height:1.5}
td,th {vertical-align:top; text-align:left; padding:.8rem; border-bottom:1px solid #dfe4e9}
td:first-child {font-weight:600; width:24%}
th {background:#e6edf7}
tr:last-child td {border:0}
small {white-space:nowrap}
@media(max-width:58rem) {
  article {display:flex; flex-direction:column; padding:1rem; gap:1.4rem}
  nav {position:static; width:100%; max-height:none}
  nav ol {columns:2 13rem}
  nav li {break-inside:avoid}
  header {margin-bottom:.45rem}
}
@media print {
  body {background:white; font-size:11pt}
  article {display:block; padding:0}
  article+article {break-before:page}
  nav,.jump {display:none}
  h2,h3 {break-after:avoid}
  pre,tr,blockquote,img {break-inside:avoid}
  pre {color:black; background:white}
  table {min-width:auto; font-size:10pt}
  .scroll {overflow:visible}
}
</style>
</head>
<body><main><!-- guides --></main></body>
</html>"""

if __name__ == "__main__":
    print(build())
