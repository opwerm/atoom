"""samples.py CORPORA HALF OUT: texts of a known language and length, cut from sentences of Tatoeba (OPUS v2023-04-12, CC BY 2.0).
Even lines are for setting the numbers of the detector, odd ones for measuring. A line of the output: language, words, text."""
import gzip, random, re, sys
corpora, half, out = sys.argv[1], int(sys.argv[2]), sys.argv[3]
TAGS = 'en ru nl bg bs cs da de el es fi fr hr hu it mk nb pl pt ro sl sr sv'.split()
WORD = re.compile(r"[^\W\d_]+(?:['’-][^\W\d_]+)*")
with open(out, 'w', encoding='utf-8') as o:
    for tag in TAGS:
        ls = [l.strip() for i, l in enumerate(gzip.open(f'{corpora}/tatoeba/{tag}/{tag}.txt.gz', 'rt', encoding='utf-8')) if i % 2 == half]
        r = random.Random(half); r.shuffle(ls)
        for n in (1, 2, 3, 5, 8, 13, 20, 40):
            k = 0
            if n <= 8:
                for l in ls:
                    m = list(WORD.finditer(l))
                    if len(m) >= n:
                        at = r.randrange(len(m) - n + 1)  # any place of the sentence, not its beginning alone
                        o.write(f'{tag}\t{n}\t{l[m[at].start():m[at + n - 1].end()]}\n'); k += 1
                        if k == 400: break
            else:
                while k < 200:
                    t = ''
                    while len(WORD.findall(t)) < n: t += r.choice(ls) + ' '
                    o.write(f'{tag}\t{n}\t{t.strip()}\n'); k += 1
