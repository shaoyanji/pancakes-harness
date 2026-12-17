"""Private SQLite worker embedded by package recall."""

import json
import re
import sqlite3
import sys
import unicodedata


STOP = set("""
    an and are as at be by can do did does for from how in is it me my of on or
    our please the this that to was we what when where which who why with you
""".split())
CJK = r"\u3040-\u30ff\u3400-\u9fff"
RUNS = re.compile(rf"([{CJK}]+)|([^\W_{CJK}]+)")


def terms(text, *, indexing=False):
    text = unicodedata.normalize("NFC", text.casefold())
    # Overlapping pairs allow lookup inside unsegmented Chinese/Japanese text.
    for pairs, word in RUNS.findall(text):
        if word:
            if word not in STOP and (len(word) > 1 or word.isalpha() or indexing or text.strip() == word):
                yield word
        else:
            if indexing or len(pairs) == 1:
                yield from pairs
            for i in range(len(pairs) - 1):
                yield pairs[i:i + 2]


def build(db, rows):
    db.execute("CREATE TABLE facts (pos INTEGER PRIMARY KEY, cost INTEGER, body TEXT)")
    db.execute("""CREATE TABLE postings (
        term TEXT, pos INTEGER, PRIMARY KEY (term, pos)
    ) WITHOUT ROWID""")
    seen = set()
    for pos, body in enumerate(reversed(rows)):
        text = json.loads(body)["t"]
        key = " ".join(unicodedata.normalize("NFC", text.casefold()).split())
        if key in seen:
            continue
        seen.add(key)
        db.execute("INSERT INTO facts VALUES (?, ?, ?)", (pos, len(body.encode()), body))
        db.executemany("INSERT INTO postings VALUES (?, ?)",
                       ((term, pos) for term in sorted(set(terms(text, indexing=True)))))


def search(db, query):
    db.execute("CREATE TEMP TABLE wanted (term TEXT PRIMARY KEY)")
    db.executemany("INSERT INTO wanted VALUES (?)", ((t,) for t in sorted(set(terms(query)))))
    # Match distinct terms first, breaking ties by rarity then newest event.
    ranked = db.execute("""
        WITH hits AS (
            SELECT pos, count(*) OVER (PARTITION BY term) AS frequency
            FROM wanted CROSS JOIN postings USING (term)
        )
        SELECT pos, cost FROM hits JOIN facts USING (pos)
        GROUP BY pos, cost ORDER BY count(*) DESC, min(frequency), pos
    """)
    result = []
    remaining = 1024 - 2  # array brackets
    for pos, cost in ranked:
        cost += bool(result)  # comma
        if cost <= remaining:
            result.append(db.execute("SELECT body FROM facts WHERE pos = ?", (pos,)).fetchone()[0])
            remaining -= cost
            if len(result) == 3:
                break
    sys.stdout.buffer.write(("[" + ",".join(result) + "]").encode())


with sqlite3.connect("recall.db") as connection:
    connection.execute("PRAGMA temp_store=MEMORY")
    operation = {"build": build, "search": search}[sys.argv[1]]
    operation(connection, json.load(sys.stdin.buffer))
