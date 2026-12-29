package executor

// keywordList is kwlist.h of PostgreSQL 18.3: the category, + for a bare label, the word.
const keywordList = `
U+abort U+absent U+absolute U+access U+action U+add U+admin U+after U+aggregate R+all U+also U+alter U+always
R+analyse R+analyze R+and R+any R-array R-as R+asc U+asensitive U+assertion U+assignment R+asymmetric U+at U+atomic
U+attach U+attribute T+authorization U+backward U+before U+begin C+between C+bigint T+binary C+bit C+boolean R+both
U+breadth U+by U+cache U+call U+called U+cascade U+cascaded R+case R+cast U+catalog U+chain C-char C-character
U+characteristics R+check U+checkpoint U+class U+close U+cluster C+coalesce R+collate T+collation R+column U+columns
U+comment U+comments U+commit U+committed U+compression T+concurrently U+conditional U+configuration U+conflict
U+connection R+constraint U+constraints U+content U+continue U+conversion U+copy U+cost R-create T+cross U+csv U+cube
U+current R+current_catalog R+current_date R+current_role T+current_schema R+current_time R+current_timestamp
R+current_user U+cursor U+cycle U+data U+database U-day U+deallocate C+dec C+decimal U+declare R+default U+defaults
R+deferrable U+deferred U+definer U+delete U+delimiter U+delimiters U+depends U+depth R+desc U+detach U+dictionary
U+disable U+discard R+distinct R+do U+document U+domain U+double U+drop U+each R+else U+empty U+enable U+encoding
U+encrypted R+end U+enforced U+enum U+error U+escape U+event R-except U+exclude U+excluding U+exclusive U+execute
C+exists U+explain U+expression U+extension U+external C+extract R+false U+family R-fetch U-filter U+finalize U+first
C+float U+following R-for U+force R+foreign U+format U+forward T+freeze R-from T+full U+function U+functions
U+generated U+global R-grant U+granted C+greatest R-group C+grouping U+groups U+handler R-having U+header U+hold
U-hour U+identity U+if T+ilike U+immediate U+immutable U+implicit U+import R+in U+include U+including U+increment
U+indent U+index U+indexes U+inherit U+inherits R+initially U+inline T+inner C+inout U+input U+insensitive U+insert
U+instead C+int C+integer R-intersect C+interval R-into U+invoker T+is T-isnull U+isolation T+join C+json
C+json_array C+json_arrayagg C+json_exists C+json_object C+json_objectagg C+json_query C+json_scalar C+json_serialize
C+json_table C+json_value U+keep U+key U+keys U+label U+language U+large U+last R+lateral R+leading U+leakproof
C+least T+left U+level T+like R-limit U+listen U+load U+local R+localtime R+localtimestamp U+location U+lock U+locked
U+logged U+mapping U+match U+matched U+materialized U+maxvalue U+merge C+merge_action U+method U-minute U+minvalue
U+mode U-month U+move U+name U+names C+national T+natural C+nchar U+nested U+new U+next U+nfc U+nfd U+nfkc U+nfkd
U+no C+none C+normalize U+normalized R+not U+nothing U+notify T-notnull U+nowait R+null C+nullif U+nulls C+numeric
U+object U+objects U+of U+off R-offset U+oids U+old U+omit R-on R+only U+operator U+option U+options R+or R-order
U+ordinality U+others C+out T+outer U-over T-overlaps C+overlay U+overriding U+owned U+owner U+parallel U+parameter
U+parser U+partial U+partition U+passing U+password U+path U+period R+placing U+plan U+plans U+policy C+position
U+preceding C-precision U+prepare U+prepared U+preserve R+primary U+prior U+privileges U+procedural U+procedure
U+procedures U+program U+publication U+quote U+quotes U+range U+read C+real U+reassign U+recursive U+ref R+references
U+referencing U+refresh U+reindex U+relative U+release U+rename U+repeatable U+replace U+replica U+reset U+restart
U+restrict U+return R-returning U+returns U+revoke T+right U+role U+rollback U+rollup U+routine U+routines C+row
U+rows U+rule U+savepoint U+scalar U+schema U+schemas U+scroll U+search U-second U+security R+select U+sequence
U+sequences U+serializable U+server U+session R+session_user U+set C+setof U+sets U+share U+show T+similar U+simple
U+skip C+smallint U+snapshot R+some U+source U+sql U+stable U+standalone U+start U+statement U+statistics U+stdin
U+stdout U+storage U+stored U+strict U+string U+strip U+subscription C+substring U+support R+symmetric U+sysid
U+system R+system_user R+table U+tables T+tablesample U+tablespace U+target U+temp U+template U+temporary U+text
R+then U+ties C+time C+timestamp R-to R+trailing U+transaction U+transform C+treat U+trigger C+trim R+true U+truncate
U+trusted U+type U+types U+uescape U+unbounded U+uncommitted U+unconditional U+unencrypted R-union R+unique U+unknown
U+unlisten U+unlogged U+until U+update R+user R+using U+vacuum U+valid U+validate U+validator U+value C+values
C+varchar R+variadic U-varying T+verbose U+version U+view U+views U+virtual U+volatile R+when R-where U+whitespace
R-window R-with U-within U-without U+work U+wrapper U+write U+xml C+xmlattributes C+xmlconcat C+xmlelement
C+xmlexists C+xmlforest C+xmlnamespaces C+xmlparse C+xmlpi C+xmlroot C+xmlserialize C+xmltable U-year U+yes U+zone`
