-- P18-154: json_strip_nulls, jsonb_strip_nulls and json_array_length
select json_strip_nulls('{"b": 1.50e1, "a": null, "b": {"x": null, "y": [1, null, {"z": null}]}, "e\u00e9\n\"": "t\/\t\u0001"}'), jsonb_strip_nulls('{"b": 1.50e1, "a": null, "c": {"x": null, "y": [1, null, {"z": null}]}, "e\u00e9\n\"": "t\/\t\u0001"}');
select json_strip_nulls('[1, null, {"a": null, "b": [null]}]', true), jsonb_strip_nulls('[1, null, {"a": null, "b": [null]}]', true), json_strip_nulls('[null]', strip_in_arrays => true), jsonb_strip_nulls('[null, {}]', false);
select json_strip_nulls('null'), jsonb_strip_nulls('null'), json_strip_nulls(' "a" '), jsonb_strip_nulls('1.10'), json_strip_nulls(null), jsonb_strip_nulls(null), json_strip_nulls('{"a":1}', null), json_strip_nulls('{}'), jsonb_strip_nulls('[]'), json_strip_nulls('[ ]');
select json_strip_nulls('{"a":'); select jsonb_strip_nulls('{"a" 1}');
create table js1(id int, a json, b jsonb); insert into js1 values (1, '{"a":null,"c":2}', '{"a":null,"c":2}'), (2, null, null), (3, '[null]', '[null]');
select id, json_strip_nulls(a), jsonb_strip_nulls(b), jsonb_strip_nulls(b, id = 3), pg_typeof(json_strip_nulls(a)), pg_typeof(jsonb_strip_nulls(b)) from js1 order by id; select id from js1 where jsonb_strip_nulls(b) = '{"c":2}';
select json_array_length('[1,[2],null]'), jsonb_array_length('[]'), json_array_length(null), jsonb_array_length('[1, 2]'); select json_array_length('{"a":1}'); select jsonb_array_length('1'); select jsonb_array_length('{}');
