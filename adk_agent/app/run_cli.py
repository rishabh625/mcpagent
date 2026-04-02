import asyncio
import sys

from google.adk.artifacts.in_memory_artifact_service import InMemoryArtifactService
from google.adk.runners import Runner
from google.adk.sessions import InMemorySessionService
from google.genai import types

from pathfinder_agent.agent import root_agent, toolset


async def async_main() -> None:
    session_service = InMemorySessionService()
    artifact_service = InMemoryArtifactService()

    session = await session_service.create_session(
        state={}, app_name="pathfinder_mcp_app", user_id="user"
    )

    prompt = (
        "Ping the MCP server with message 'hello' and tell me if it worked."
        if len(sys.argv) < 2
        else " ".join(sys.argv[1:])
    )
    content = types.Content(role="user", parts=[types.Part(text=prompt)])

    runner = Runner(
        app_name="pathfinder_mcp_app",
        agent=root_agent,
        artifact_service=artifact_service,
        session_service=session_service,
    )

    async for event in runner.run_async(
        session_id=session.id,
        user_id=session.user_id,
        new_message=content,
    ):
        if hasattr(event, "to_json"):
            print(event.to_json())
        else:
            print(str(event))

    await toolset.close()


if __name__ == "__main__":
    asyncio.run(async_main())
