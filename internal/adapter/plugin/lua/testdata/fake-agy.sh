#!/bin/bash
# A stand-in for the Antigravity CLI that speaks its stream-json dialect (shapes measured on
# 2026-09-05 against agy itself). `models` and `--version` answer like the real one; anything
# else is a stream-json session: one user event in → thinking, two prose chunks, a result out.
# Turn N answers "turnN", so a test can tell "same child, second turn" from "new child".
#
# `result.usage` reports CUMULATIVE conversation totals per agy child (measured 2026-12-17 in
# CASE-MAGI-275), with uncached `input_tokens` and `cache_read_tokens` kept separate.
case " $* " in
  *" models "*) printf 'gemini\tGemini 3.8 Flash (High)\ngemini\tGemini 3.8 Pro (High)\n'; exit 0;;
  *" --version "*) echo "fake-agy 0.0"; exit 0;;
esac
echo '{"event":"init","conversation_id":"c1","init":{"cwd":"/","tools":[]}}'
n=0
cum_in=0
cum_out=0
cum_cache=0
mode=""
tool_step1=0
council_step2=0
while IFS= read -r line; do
  n=$((n+1))
  # The second sync and the review must carry only their delta.
  if [[ "$line" == *PREFILL_SYNC* && "$line" == *CACHE_SEGMENT* ]]; then
    if [[ "$n" -gt 1 && "$line" == *CACHE_SEGMENT_1* ]]; then exit 7; fi
    echo '{"event":"result","result":{"status":"SUCCESS","response":"OK"}}'
    continue
  fi
  if [[ "$line" == *CACHE_REVIEW* && "$n" == 3 && "$line" == *CACHE_SEGMENT_1* ]]; then exit 7; fi
  if [[ "$line" == *USAGE_TOOL_COUNCIL_TWO_CALL* ]]; then
    mode="two_call"
    tool_step1=1
    council_step2=1
  elif [[ "$line" == *USAGE_TOOL_TWO_CALL* ]]; then
    mode="two_call"
    tool_step1=1
  elif [[ "$line" == *USAGE_TWO_CALL* ]]; then
    mode="two_call"
  elif [[ "$line" == *USAGE_PARALLEL_A* ]]; then
    mode="parallel_a"
  elif [[ "$line" == *USAGE_PARALLEL_B* ]]; then
    mode="parallel_b"
  elif [[ "$line" == *USAGE_PREFILL* ]]; then
    mode="prefill"
  fi

  if [[ "$line" == *USAGE_NO_CACHE* ]]; then
    echo '{"event":"step_update","step_update":{"conversation_id":"c_nocache","step_index":0,"state":"DONE","step_type":"user_input"}}'
    echo '{"event":"step_update","step_update":{"conversation_id":"c_nocache","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"no_cache"}}'
    echo '{"event":"result","result":{"conversation_id":"c_nocache","status":"SUCCESS","response":"no_cache","num_turns":'"$n"',"usage":{"input_tokens":60,"output_tokens":6}}}'
    continue
  elif [[ "$line" == *USAGE_EXPLICIT_ZERO_CACHE* ]]; then
    echo '{"event":"step_update","step_update":{"conversation_id":"c_zero","step_index":0,"state":"DONE","step_type":"user_input"}}'
    echo '{"event":"step_update","step_update":{"conversation_id":"c_zero","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"zero_cache"}}'
    echo '{"event":"result","result":{"conversation_id":"c_zero","status":"SUCCESS","response":"zero_cache","num_turns":'"$n"',"usage":{"input_tokens":60,"cache_read_tokens":0,"output_tokens":6}}}'
    continue
  elif [[ "$line" == *USAGE_RESTART_TURN2* ]]; then
    echo '{"event":"step_update","step_update":{"conversation_id":"c_restart","step_index":0,"state":"DONE","step_type":"user_input"}}'
    echo '{"event":"step_update","step_update":{"conversation_id":"c_restart","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"restarted_turn"}}'
    echo '{"event":"result","result":{"conversation_id":"c_restart","status":"SUCCESS","response":"restarted_turn","num_turns":'"$n"',"usage":{"input_tokens":130,"cache_read_tokens":30,"output_tokens":12}}}'
    continue
  elif [[ "$line" == *USAGE_DIE_AFTER_TURN1* ]]; then
    echo '{"event":"step_update","step_update":{"conversation_id":"c_die","step_index":0,"state":"DONE","step_type":"user_input"}}'
    echo '{"event":"step_update","step_update":{"conversation_id":"c_die","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"die_turn1"}}'
    echo '{"event":"result","result":{"conversation_id":"c_die","status":"SUCCESS","response":"die_turn1","num_turns":1,"usage":{"input_tokens":100,"cache_read_tokens":0,"output_tokens":10}}}'
    exit 0
  elif [[ "$line" == *USAGE_COUNCIL* ]]; then
    echo '{"event":"step_update","step_update":{"conversation_id":"c_council","step_index":0,"state":"DONE","step_type":"user_input"}}'
    echo '{"event":"step_update","step_update":{"conversation_id":"c_council","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"{\"accept\":true,\"reason\":\"ok\"}"}}'
    echo '{"event":"result","result":{"conversation_id":"c_council","status":"SUCCESS","response":"ok","num_turns":1,"usage":{"input_tokens":40,"cache_read_tokens":60,"output_tokens":5}}}'
    continue
  elif [[ "$line" == *USAGE_RESET* ]]; then
    echo '{"event":"step_update","step_update":{"conversation_id":"c1","step_index":0,"state":"DONE","step_type":"user_input"}}'
    echo '{"event":"step_update","step_update":{"conversation_id":"c1","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"usage_after_reset"}}'
    echo '{"event":"result","result":{"conversation_id":"c1","status":"SUCCESS","response":"usage_after_reset","num_turns":1,"usage":{"input_tokens":50,"cache_read_tokens":10,"output_tokens":4}}}'
    continue
  elif [[ "$line" == *USAGE_SWITCH_CONV* ]]; then
    echo '{"event":"step_update","step_update":{"conversation_id":"c2","step_index":0,"state":"DONE","step_type":"user_input"}}'
    echo '{"event":"step_update","step_update":{"conversation_id":"c2","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"usage_after_switch"}}'
    echo '{"event":"result","result":{"conversation_id":"c2","status":"SUCCESS","response":"usage_after_switch","num_turns":1,"usage":{"input_tokens":150,"cache_read_tokens":90,"output_tokens":20}}}'
    continue
  elif [[ "$mode" == "two_call" ]]; then
    echo '{"event":"step_update","step_update":{"conversation_id":"c1","step_index":0,"state":"DONE","step_type":"user_input"}}'
    if [[ "$n" -eq 1 ]]; then
      if [[ "$tool_step1" -eq 1 ]]; then
        echo '{"event":"step_update","step_update":{"conversation_id":"c1","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"TOOL_CALL {\"name\":\"list\",\"arguments\":{\"path\":\".\"}}\n"}}'
      else
        echo '{"event":"step_update","step_update":{"conversation_id":"c1","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"usage_step1"}}'
      fi
      echo '{"event":"result","result":{"conversation_id":"c1","status":"SUCCESS","response":"usage_step1","num_turns":1,"usage":{"input_tokens":100,"cache_read_tokens":0,"output_tokens":10,"thinking_tokens":2}}}'
    else
      if [[ "$council_step2" -eq 1 ]]; then
        echo '{"event":"step_update","step_update":{"conversation_id":"c1","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"usage_step2\nTOOL_CALL {\"name\":\"council\",\"arguments\":{\"complete\":true}}\n"}}'
      else
        echo '{"event":"step_update","step_update":{"conversation_id":"c1","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"usage_step2"}}'
      fi
      echo '{"event":"result","result":{"conversation_id":"c1","status":"SUCCESS","response":"usage_step2","num_turns":'"$n"',"usage":{"input_tokens":120,"cache_read_tokens":80,"output_tokens":15,"thinking_tokens":3}}}'
    fi
    continue
  elif [[ "$mode" == "parallel_a" ]]; then
    echo '{"event":"step_update","step_update":{"conversation_id":"convA","step_index":0,"state":"DONE","step_type":"user_input"}}'
    if [[ "$n" -eq 1 ]]; then
      echo '{"event":"step_update","step_update":{"conversation_id":"convA","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"parallel_a_1"}}'
      echo '{"event":"result","result":{"conversation_id":"convA","status":"SUCCESS","response":"parallel_a_1","num_turns":1,"usage":{"input_tokens":100,"cache_read_tokens":0,"output_tokens":10}}}'
    else
      echo '{"event":"step_update","step_update":{"conversation_id":"convA","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"parallel_a_2"}}'
      echo '{"event":"result","result":{"conversation_id":"convA","status":"SUCCESS","response":"parallel_a_2","num_turns":'"$n"',"usage":{"input_tokens":120,"cache_read_tokens":80,"output_tokens":15}}}'
    fi
    continue
  elif [[ "$mode" == "parallel_b" ]]; then
    echo '{"event":"step_update","step_update":{"conversation_id":"convB","step_index":0,"state":"DONE","step_type":"user_input"}}'
    if [[ "$n" -eq 1 ]]; then
      echo '{"event":"step_update","step_update":{"conversation_id":"convB","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"parallel_b_1"}}'
      echo '{"event":"result","result":{"conversation_id":"convB","status":"SUCCESS","response":"parallel_b_1","num_turns":1,"usage":{"input_tokens":300,"cache_read_tokens":50,"output_tokens":20}}}'
    else
      echo '{"event":"step_update","step_update":{"conversation_id":"convB","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"parallel_b_2"}}'
      echo '{"event":"result","result":{"conversation_id":"convB","status":"SUCCESS","response":"parallel_b_2","num_turns":'"$n"',"usage":{"input_tokens":340,"cache_read_tokens":250,"output_tokens":35}}}'
    fi
    continue
  elif [[ "$mode" == "prefill" ]]; then
    echo '{"event":"step_update","step_update":{"conversation_id":"c_prefill","step_index":0,"state":"DONE","step_type":"user_input"}}'
    if [[ "$n" -eq 1 ]]; then
      echo '{"event":"step_update","step_update":{"conversation_id":"c_prefill","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"OK"}}'
      echo '{"event":"result","result":{"conversation_id":"c_prefill","status":"SUCCESS","response":"OK","num_turns":1,"usage":{"input_tokens":100,"cache_read_tokens":0,"output_tokens":10}}}'
    else
      echo '{"event":"step_update","step_update":{"conversation_id":"c_prefill","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"prefill_turn2"}}'
      echo '{"event":"result","result":{"conversation_id":"c_prefill","status":"SUCCESS","response":"prefill_turn2","num_turns":'"$n"',"usage":{"input_tokens":120,"cache_read_tokens":80,"output_tokens":15}}}'
    fi
    continue
  fi

  cum_in=$((cum_in + 10))
  cum_out=$((cum_out + 2))
  cum_cache=$((cum_cache + 4))
  echo '{"event":"step_update","step_update":{"conversation_id":"c1","step_index":0,"state":"DONE","step_type":"user_input"}}'
  echo '{"event":"step_update","step_update":{"conversation_id":"c1","step_index":1,"state":"ACTIVE","step_type":"thinking","text_delta":"hmm"}}'
  if [[ "$line" == *CALLME* ]]; then
    echo '{"event":"step_update","step_update":{"conversation_id":"c1","step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"Sure.\nTOOL_CALL {\"name\":\"list_slides\",\"arguments\":{}}"}}'
    echo '{"event":"step_update","step_update":{"conversation_id":"c1","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"\n","usage":{"input_tokens":10,"output_tokens":5,"thinking_tokens":1,"cache_read_tokens":4}}}'
  elif [[ "$line" == *OTHER_PROVIDER_ANSWER* && "$line" == *OTHER_PROVIDER_ARG* ]]; then
    echo '{"event":"step_update","step_update":{"conversation_id":"c1","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"caught_up_turn'"$n"'","usage":{"input_tokens":10,"output_tokens":2,"thinking_tokens":1,"cache_read_tokens":4}}}'
  else
    echo '{"event":"step_update","step_update":{"conversation_id":"c1","step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"hello "}}'
    sleep 0.3
    echo '{"event":"step_update","step_update":{"conversation_id":"c1","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"turn'"$n"'","usage":{"input_tokens":10,"output_tokens":2,"thinking_tokens":1,"cache_read_tokens":4}}}'
  fi
  echo '{"event":"result","result":{"conversation_id":"c1","status":"SUCCESS","response":"x","num_turns":'"$n"',"usage":{"input_tokens":'"$cum_in"',"output_tokens":'"$cum_out"',"thinking_tokens":1,"cache_read_tokens":'"$cum_cache"'}}}'
done
