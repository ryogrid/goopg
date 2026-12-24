-- Casts between geometric types are functions, and box and lseg are arrays of points.
select box('((2,0),(2,4),(0,0))'::polygon), '((2,0),(2,4),(0,0))'::polygon::box, '<(2,0),3>'::circle::box, '<(2,0),3>'::circle::point;
select b, b::polygon, b::circle, b::point, b::lseg from (select '(1,2),(3,4)'::box b) x;
select point '(1,2)'::box, polygon '((2,0),(2,4),(0,0))'::circle, polygon '((2,0),(2,4),(0,0))'::path, path '((2,0),(2,4),(0,0))'::polygon, lseg '((1,2),(3,4))'::point;
select circle(point(1,2), 3.5);
select polygon(4, circle '<(1,2),0>');
select polygon(1, circle '<(1,2),1>');
select '[(1,2),(3,4)]'::path::polygon;
create table g (p polygon, b box);
insert into g values (box '(1,2),(3,4)', point '(1,2)'), (path '((1,2),(3,4),(5,6))', null);
insert into g(b) values (circle '<(1,2),3>');
select p, b, p::circle, p::point, p::path, b::circle, box(p), circle(b), b[0], b[1], b[2], (b[1])[0], b[0][0] from g;
select b[0], b[1], (b[1])[1] from (select '[(1,2),(3,4)]'::lseg b) x;
select box('4,4,4,4'), circle('<(1,2),3>'), point('1,2'), polygon('1,2,3,4');
select box('x');
