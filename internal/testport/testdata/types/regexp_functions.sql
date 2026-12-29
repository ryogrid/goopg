create database utf template template0 lc_collate 'C.UTF-8' lc_ctype 'C.UTF-8';
\c utf
-- The longest match wins, not the first alternative, and a part takes over the
-- greediness of the whole.
SELECT regexp_match('foobarbequebaz', 'foo|foobar'), substring('xabcabcy' from 'ab|abc|abcabc');
SELECT substring('XY1234Z', 'Y*([0-9]{1,3})'), substring('XY1234Z', 'Y*?([0-9]{1,3})');
SELECT regexp_match('abc01234xyz', '(.*)(\d+)(.*)'), regexp_match('abc01234xyz', '(.*?)(\d+)(.*)'),
  regexp_match('abc01234xyz', '(?:(.*?)(\d+)(.*)){1,1}');
SELECT 'abcabc' ~ '^(abc)\1$', 'abcabd' ~ '^(abc)\1$', regexp_match('aXbbYb', '(?<=X)b+(?=Y)'), regexp_match('ab ac ad', 'a(?!b).');
SELECT regexp_replace('the cat sat', '\m(.)', '<\1>', 'g'), regexp_replace('the cat sat', '\M', '|', 'g'), regexp_count('the cat', '\y');
SELECT 'a.b' ~ '***=a.b', 'axb' ~ '***=a.b', 'AB' ~ '(?i)ab', E'a\nb' ~ '(?n)^b', E'a\nb' ~ '^b', 'ab' ~ '(?x) a b # comment';
SELECT 'été' ~ '^\w+$', 'ÉTÉ' ~* '^été$', regexp_match('日本語', '本(.)'), regexp_instr('日本語x', 'x'), length(regexp_substr('日本語', '..'));
SELECT E'a\nb' ~ 'a.b', E'a\nb' ~ 'a[^x]b', regexp_match(E'a\nb', 'a.b', 'n'), regexp_match(E'a\nb', 'b$', 'w');

-- options
SELECT regexp_match('a+', 'a+', 'q'), regexp_match('aa+', 'a+', 'b'), regexp_match('a b', 'a b', 'x'), regexp_match('ABC', 'b', 'i'), regexp_match('ABC', 'b', 'ic');
SELECT regexp_match('abc', 'b', 'z');
SELECT regexp_match('abc', 'b', 'é');
SELECT regexp_match('abc', 'b', 'g');
SELECT regexp_like('abc', 'b', 'g');
SELECT regexp_count('abc', 'b', 1, 'g');
SELECT regexp_instr('abc', 'b', 1, 1, 0, 'g');
SELECT regexp_substr('abc', 'b', 1, 1, 'g');
SELECT regexp_split_to_array('abc', 'b', 'g');
SELECT * FROM regexp_split_to_table('abc', 'b', 'g');
SELECT regexp_replace('abc', 'b', 'x', '1z');
SELECT regexp_replace('abc', 'b', 'x', 'z1');
SELECT regexp_replace('abc', 'b', 'x', 0);
SELECT regexp_replace('abc', 'b', 'x', 1, -1);
SELECT regexp_instr('abc', 'b', 1, 0);
SELECT regexp_instr('abc', 'b', 1, 1, 2);
SELECT regexp_instr('abc', 'b', 1, 1, 0, 'i', -1);

-- invalid patterns
SELECT 'a' ~ '(';
SELECT 'a' ~ 'a)';
SELECT 'a' ~ '[a';
SELECT 'a' ~ 'a**';
SELECT 'a' ~ 'a{2,1}';
SELECT 'a' ~ '\2(a)';
SELECT 'a' ~ '[b-a]';
SELECT 'a' ~ '[[:foo:]]';
SELECT 'a' ~ E'a\\';
SELECT 'a' ~ '(?k)a';
SELECT regexp_match('a', '(');
SELECT * FROM regexp_matches('a', '(');
SELECT regexp_matches('a', '(');
SELECT regexp_replace('a', '(', 'b');
SELECT 'x' ~ repeat('x*y*z*', 1000);

-- NULL, no match, and empty matches
SELECT regexp_match(NULL, 'a'), regexp_match('b', 'a'), regexp_match('a', 'a', NULL), regexp_replace('a', 'a', NULL), regexp_replace('a', 'a', 'b', NULL::text);
SELECT regexp_matches('b', 'a'), 1;
SELECT count(*) FROM regexp_matches('abc', 'b', NULL);
SELECT regexp_matches('abc', '', 'g');
SELECT regexp_match('foobar', 'foo(baz)?bar'), regexp_match('x', '()x'), regexp_match('foo', 'foo(bar)?') IS NULL, substring('foo', 'foo(bar)?') IS NULL;
SELECT regexp_split_to_array('hello', ''), regexp_split_to_array(' a  b ', '\s+'), regexp_split_to_array('', 'x'), regexp_split_to_array('abc', 'abc');
SELECT i, x FROM regexp_split_to_table('the quick  fox', '\s') WITH ORDINALITY t(x, i);
SELECT regexp_split_to_table('a,b,c', ',') AS s, 1 AS n;
SELECT regexp_match(E'a "b" {c}\n,d\\', '(a) ("b") ({c}\s)(,d\\)');

-- replacement and positions
SELECT regexp_replace('abcabc', 'b(.)', '[\1\&\\\2\x\0]'), regexp_replace('abc', 'b', 'x\'), regexp_replace('foo', '(x)?', '-\1-', 'g');
SELECT regexp_replace('A PostgreSQL function', 'a|e|i|o|u', 'X', 1, 3, 'i'), regexp_replace('A PostgreSQL function', 'a|e|i|o|u', 'X', 6), regexp_replace('abc', '^.', 'X', 2, 0);
SELECT regexp_replace('abc', 'x*', '-', 'g'), regexp_replace('abc', '', '-', 4, 1), regexp_replace('abc', '', '-', 5, 1), regexp_replace('$1 abc', 'b', '$1${2}');
SELECT regexp_count('123123123123123', '123', 3), regexp_count('ABCABCABCABC', 'abc', 1, 'i'), regexp_count('abc', '', 9);
SELECT regexp_instr('abcabcabc', 'a(b)(c)', 2, 2, 1, '', 2), regexp_instr('abc', 'a(b)', 1, 1, 0, '', 2), regexp_instr('abc', 'z'), regexp_instr('abc', '(z)?a', 1, 1, 0, '', 1);
SELECT regexp_substr('abcabcabc', 'a.', 2, 2), regexp_substr('abc', 'a(b)(c)', 1, 1, '', 2), regexp_substr('abc', 'a', 1, 2) IS NULL, regexp_substr('abc', 'a(z)?', 1, 1, '', 1) IS NULL;
SELECT regexp_match('xay', '^a|(?<=x)a'), regexp_substr('xay', '(?<=x)a', 2), regexp_substr('xay', '^a', 2) IS NULL;

-- SIMILAR TO and SUBSTRING
CREATE TABLE sim(a text, p text, e text);
INSERT INTO sim VALUES ('abc', 'a%', NULL), ('abc', 'a#%', '#'), ('a%', 'a#%', '#'), (NULL, 'a', NULL), ('a"c', 'a#"#"#"c', '#');
SELECT a, p, a SIMILAR TO p AS s, a SIMILAR TO p ESCAPE '#' AS es, a NOT SIMILAR TO p ESCAPE e AS n FROM sim WHERE p NOT LIKE '%"%' ORDER BY p, a;
SELECT substring(a SIMILAR p ESCAPE '#') FROM sim ORDER BY p, a;
SELECT substring('abcdefg' SIMILAR 'a#"%#"g' ESCAPE '#'), substring('abcdefg', 'a#"%#"g', '#'), substring('abcdefg' FROM 'a#"%#"g' FOR '#');
SELECT substring('abcdefg' SIMILAR 'a*#"%#"g*' ESCAPE '#'), substring('abcdefg' SIMILAR '%#"[b-d]+#"%' ESCAPE '#');
SELECT 'abcdefg' SIMILAR TO 'a#"%#"g' ESCAPE '#', 'a[b' SIMILAR TO 'a\[b', 'ab' SIMILAR TO '(a|x)(b|y)', 'a.b' SIMILAR TO 'a.b', 'axb' SIMILAR TO 'a.b';
SELECT similar_to_escape('a%_(b)[^%]'), similar_to_escape('a#%', '#'), similar_escape('a%', NULL), similar_to_escape('[]a]b.', ''), similar_to_escape('é%é', 'é');
CREATE VIEW simv AS SELECT a SIMILAR TO 'a%' AS x, a SIMILAR TO p AS y, substring(a SIMILAR 'a#"%#"c' ESCAPE '#') AS z, substring(a SIMILAR p ESCAPE e) AS w FROM sim;
SELECT pg_get_viewdef('simv');
SELECT * FROM simv ORDER BY 1, 2, 3, 4;
EXPLAIN (COSTS OFF) SELECT * FROM sim WHERE a SIMILAR TO 'ab_%';
EXPLAIN (COSTS OFF) SELECT * FROM sim WHERE a SIMILAR TO p ESCAPE '#';
EXPLAIN (VERBOSE, COSTS OFF) SELECT substring(a SIMILAR '#"%#"c' ESCAPE '#'), substring(a SIMILAR p ESCAPE e) FROM sim;
SELECT 'abc' SIMILAR TO 'ab' ESCAPE '##';
SELECT a SIMILAR TO 'ab' ESCAPE '##' FROM sim WHERE false;
SELECT substring('abc' SIMILAR 'a#"b#"c#"' ESCAPE '#');
SELECT 'abc' SIMILAR TO NULL, 'abc' SIMILAR TO 'abc' ESCAPE NULL;

-- other string types
CREATE TABLE rt(c char(5), v varchar(5), n name);
INSERT INTO rt VALUES ('ab', 'ab', 'ab');
SELECT c ~ 'b$', c ~ 'b  ', v ~ 'b$', n ~ '^(ab)$', n !~* 'AB', regexp_replace(c, ' ', '-', 'g') || '|', regexp_match(c, '.*') FROM rt;
SELECT v FROM rt WHERE v ~ c;

-- a pattern of every row, and a function of an index
CREATE TABLE rows_p AS SELECT i, 'x' || i AS s, 'x(' || i || '|' || i % 7 || ')$' AS p FROM generate_series(1, 2000) i;
SELECT count(*), count(*) FILTER (WHERE s ~ p), count(*) FILTER (WHERE s ~ 'x1[0-3]*$') FROM rows_p;
CREATE INDEX ON rows_p (regexp_replace(s, '\D', '', 'g'));
SELECT i FROM rows_p WHERE regexp_replace(s, '\D', '', 'g') = '77';
DROP VIEW simv;
DROP TABLE sim, rt, rows_p;
